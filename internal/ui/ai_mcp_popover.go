package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/theme"
)

const (
	mcpNarrowSidebarBreakpoint float32 = 340
	mcpBackgroundAuthTimeout           = 5 * time.Minute
	mcpControlOpTimeout                = 20 * time.Second
	// mcpCodexReloadTimeout stays above @agentclientprotocol/codex-acp's 30s
	// server startup wait so Gode does not prematurely cancel normal reloads.
	mcpCodexReloadTimeout = 40 * time.Second
	mcpRefreshTimeout     = 15 * time.Second
)

func mcpReloadTimeoutForBackend(kind ai.BackendKind, serverName string) time.Duration {
	if kind == ai.BackendACP || strings.TrimSpace(serverName) == "" {
		return mcpCodexReloadTimeout
	}
	return mcpControlOpTimeout
}

// aiMCPPopoverState holds all UI-thread-only state for the AI sidebar's MCP
// status pill, floating /mcp popover, sticky multi-incident recovery cards,
// and in-flight auth cancellation handles.
type aiMCPPopoverState struct {
	scroll                     ui.ScrollState
	recoveryScroll             ui.ScrollState
	expandedTools              map[string]bool                            // keyed by "sessionID::serverName"
	dismissedIncidents         map[string]uint64                          // keyed by "sessionID::serverName::errorKind" -> incidentSeq
	openOverflowCard           string                                     // cardKey of currently expanded <340px inline tray
	lastOverflowCard           string                                     // preserves overflowHandle binding across Esc close
	overflowHandle             ui.Handle                                  // trigger handle for Esc focus return
	refreshingSession          string                                     // sessionID currently refreshing
	busyOps                    map[string]string                          // keyed by "sessionID::serverName" -> op verb
	autoRefreshedSess          map[string]bool                            // keyed by "sessionID::backendID" -> single guarded refresh
	activeAuthCancel           map[uint64]context.CancelFunc              // opSeq -> cancel func for background CLI auth
	pendingAuthStart           map[string]bool                            // keyed by "sessionID::serverName" while BeginMCPAuth resolves off UI thread
	workspaceGen               uint64                                     // bumped on workspace switch to fence stale async callbacks
	onOpenServerSettings       func(serverName string)                    // optional test hook observing server deep-links
	onOpenServerSettingsSource func(serverName, configPath, scope string) // optional test hook observing source-aware server deep-links
}

type mcpSummaryCounts struct {
	EnabledTotal   int
	Connected      int
	Errors         int // needs-auth, auth-failed, forbidden, failed
	AuthIssues     int // needs-auth, auth-failed, forbidden
	NeedsReload    int // needs-reload, authorized-pending-reload
	UnknownPending int // configured-unknown, pending
	Disabled       int
	Conflicts      int
}

func summarizeMCPSnapshot(snap ai.MCPSessionSnapshot) mcpSummaryCounts {
	var c mcpSummaryCounts
	for _, srv := range snap.Servers {
		if srv.ReservedConflict || srv.Status == ai.MCPStatusReservedConflict {
			c.Conflicts++
			continue
		}
		if srv.DisabledInProject || srv.Status == ai.MCPStatusDisabled {
			c.Disabled++
			continue
		}
		c.EnabledTotal++
		switch srv.Status {
		case ai.MCPStatusConnected:
			c.Connected++
		case ai.MCPStatusNeedsAuth, ai.MCPStatusAuthFailed, ai.MCPStatusForbidden:
			c.Errors++
			c.AuthIssues++
		case ai.MCPStatusFailed:
			c.Errors++
		case ai.MCPStatusNeedsReload, ai.MCPStatusAuthorizedPendingReload:
			c.NeedsReload++
		case ai.MCPStatusConfiguredUnknown, ai.MCPStatusPending, "":
			c.UnknownPending++
		}
	}
	return c
}

func formatMCPStatusPill(snap ai.MCPSessionSnapshot, backendKind ai.BackendKind, narrow bool) (label, tooltip, tone string) {
	counts := summarizeMCPSnapshot(snap)

	if backendKind == ai.BackendOpenAICompat {
		conn, total := counts.Connected, counts.EnabledTotal
		if total == 0 {
			conn, total = 1, 1
		}
		return fmt.Sprintf("MCP %d/%d", conn, total),
			"直连 API 原生外部 MCP 归属 M3 · 当前仅内置 gode",
			"neutral"
	}

	if counts.EnabledTotal == 0 {
		if counts.Disabled > 0 {
			return "MCP 0/0",
				fmt.Sprintf("已启用 0 个 MCP 服务 · %d 个已停用（点击查看 /mcp）", counts.Disabled),
				"neutral"
		}
		return "MCP", "查看或刷新当前会话 MCP 服务器状态 (/mcp)", "neutral"
	}

	tipParts := []string{fmt.Sprintf("MCP 已连接 %d/%d", counts.Connected, counts.EnabledTotal)}
	if counts.Errors > 0 {
		tipParts = append(tipParts, fmt.Sprintf("%d 异常", counts.Errors))
	}
	if counts.NeedsReload > 0 {
		tipParts = append(tipParts, fmt.Sprintf("%d 待重载", counts.NeedsReload))
	}
	if counts.UnknownPending > 0 {
		tipParts = append(tipParts, fmt.Sprintf("%d 未知/待连接", counts.UnknownPending))
	}
	if counts.Disabled > 0 {
		tipParts = append(tipParts, fmt.Sprintf("%d 已停用（不计入分母）", counts.Disabled))
	}
	if counts.Conflicts > 0 {
		tipParts = append(tipParts, fmt.Sprintf("%d 冲突已隔离", counts.Conflicts))
	}
	tooltip = strings.Join(tipParts, " · ")

	switch {
	case counts.Errors > 0:
		if narrow {
			label = fmt.Sprintf("MCP · %d 异常", counts.Errors)
		} else {
			label = fmt.Sprintf("MCP %d/%d · %d 异常", counts.Connected, counts.EnabledTotal, counts.Errors)
		}
		return label, tooltip, "warning"
	case counts.NeedsReload > 0:
		if narrow {
			label = fmt.Sprintf("MCP · %d 待重载", counts.NeedsReload)
		} else {
			label = fmt.Sprintf("MCP %d/%d · %d 待重载", counts.Connected, counts.EnabledTotal, counts.NeedsReload)
		}
		return label, tooltip, "accent"
	case counts.UnknownPending > 0:
		if narrow {
			label = fmt.Sprintf("MCP · %d 未知", counts.UnknownPending)
		} else {
			label = fmt.Sprintf("MCP %d/%d · %d 未知", counts.Connected, counts.EnabledTotal, counts.UnknownPending)
		}
		return label, tooltip, "muted"
	default:
		return fmt.Sprintf("MCP %d/%d", counts.Connected, counts.EnabledTotal), tooltip, "neutral"
	}
}

func effectiveMCPErrorKind(srv ai.MCPServerStatus) string {
	ek := strings.ToLower(strings.TrimSpace(srv.ErrorKind))
	if ek != "" {
		return ek
	}
	switch srv.Status {
	case ai.MCPStatusForbidden:
		return ai.MCPErrorForbidden403
	case ai.MCPStatusReservedConflict:
		return ai.MCPErrorReservedConflict
	case ai.MCPStatusNeedsAuth, ai.MCPStatusAuthFailed:
		if srv.AuthMode == ai.MCPAuthHeader {
			return ai.MCPErrorStaticHeader401
		}
		return ai.MCPErrorOAuthExpired
	default:
		return srv.Status
	}
}

func mcpIncidentCardKey(sessionID string, srv ai.MCPServerStatus) string {
	return fmt.Sprintf("%s::%s::%s", sessionID, srv.Name, effectiveMCPErrorKind(srv))
}

func (a *App) mcpBackendInfo(sess ai.Session) (kind ai.BackendKind, isCodexACP bool, backend ai.Backend) {
	kind = sess.BackendKind
	if a.ai.mgr != nil {
		backend = a.ai.mgr.Backend(sess.BackendID)
	}
	if backend != nil {
		kind = backend.Kind()
	}
	if ab, ok := backend.(*ai.ACPBackend); ok && ab != nil {
		isCodexACP = ab.IsCodexAdapter()
	} else if kind == ai.BackendACP && strings.Contains(strings.ToLower(sess.BackendID), "codex") {
		isCodexACP = true
	}
	return kind, isCodexACP, backend
}

func (a *App) aiMCPHasNotice(sess ai.Session) bool {
	if a.ai.mgr == nil || sess.ID == "" {
		return false
	}
	kind, _, _ := a.mcpBackendInfo(sess)
	if kind == ai.BackendOpenAICompat {
		return false
	}
	counts := summarizeMCPSnapshot(a.ai.mgr.MCPSnapshot(sess.ID))
	return counts.Errors > 0 || counts.NeedsReload > 0
}

func (a *App) openMCPServerSettings(serverName string) {
	a.openMCPServerSettingsSource(serverName, "", "")
}

func (a *App) openMCPServerSettingsSource(serverName, configPath, scope string) {
	if a == nil {
		return
	}
	if a.ai.mcp.onOpenServerSettings != nil {
		a.ai.mcp.onOpenServerSettings(serverName)
	}
	if a.ai.mcp.onOpenServerSettingsSource != nil {
		a.ai.mcp.onOpenServerSettingsSource(serverName, configPath, scope)
	}
	a.openExternalMCPSettingsForSource(serverName, configPath, scope)
}

func (a *App) mcpAsyncContextValid(origMgr *ai.Manager, origGen uint64) bool {
	return a != nil && !a.winClosed.Load() && origMgr != nil && a.ai.mgr == origMgr && a.ai.mcp.workspaceGen == origGen
}

// cancelAllMCPAuthOps cancels all in-flight background CLI auth processes and
// closes any running MCP auth terminals. Safe to call on window close and
// workspace switches.
func (a *App) cancelAllMCPAuthOps() {
	if a == nil {
		return
	}
	for opSeq, cancel := range a.ai.mcp.activeAuthCancel {
		if cancel != nil {
			cancel()
		}
		delete(a.ai.mcp.activeAuthCancel, opSeq)
	}
	a.ai.mcp.activeAuthCancel = nil
	a.cancelAllMCPAuthTerminals()
}

// resetAIMCPStateForWorkspaceSwitch fences all pending async MCP callbacks,
// cancels in-flight auth operations and terminals, clears per-workspace UI
// state, and invalidates project-scoped external MCP settings previews.
func (a *App) resetAIMCPStateForWorkspaceSwitch() {
	if a == nil {
		return
	}
	// Bump workspaceGen BEFORE cancelling terminals/ops so synchronous exit
	// hooks triggered during cancellation immediately recognize the switch.
	a.ai.mcp.workspaceGen++
	a.cancelAllMCPAuthOps()
	a.ai.mcp.expandedTools = nil
	a.ai.mcp.dismissedIncidents = nil
	a.ai.mcp.openOverflowCard = ""
	a.ai.mcp.lastOverflowCard = ""
	a.ai.mcp.refreshingSession = ""
	a.ai.mcp.busyOps = nil
	a.ai.mcp.autoRefreshedSess = nil
	a.ai.mcp.pendingAuthStart = nil
	a.ai.mcp.scroll = ui.ScrollState{}
	a.ai.mcp.recoveryScroll = ui.ScrollState{}
	a.invalidateExternalMCPForWorkspaceSwitch()
}

func (a *App) mcpSlashCommandHints(sess ai.Session) (argsHint, desc string) {
	kind, isCodexACP, _ := a.mcpBackendInfo(sess)
	switch {
	case kind == ai.BackendOpenAICompat:
		return "[status|settings]", a.tr("查看内置 gode MCP 状态或打开 MCP 设置（直连 API 外部 MCP 归属 M3）", "View built-in gode MCP status or open MCP settings")
	case kind == ai.BackendACP && isCodexACP:
		return "[status|auth <名称>|reconnect|logout <名称>|settings]", a.tr("查看、OAuth 授权、无参重载 Codex MCP 或打开设置", "Inspect, OAuth login, bare reload Codex MCP, or open settings")
	case kind == ai.BackendACP:
		return "[status|settings]", a.tr("查看当前 ACP 已知 MCP 状态或打开 MCP 设置", "View known ACP MCP status or open MCP settings")
	default:
		return "[status|auth <名称>|reconnect <名称>|disable <名称>|enable <名称>|logout <名称>|settings]", a.tr("查看、授权、热重连、项目级启停或打开 MCP 设置", "Inspect, auth, reconnect, toggle, or open MCP settings")
	}
}

func (a *App) tryHandleReadOnlyMCPSlash(sess ai.Session, raw string) bool {
	cmdName, args, isSlash := ai.ParseSlashInput(strings.TrimSpace(raw))
	if !isSlash || !strings.EqualFold(cmdName, "mcp") {
		return false
	}
	sub, target := ai.ParseMCPSubcommand(args)
	if (sub != "" && sub != "status") || target != "" {
		return false
	}
	a.ai.input = ""
	a.ai.lastObservedInput = ""
	a.ai.popover = ""
	var rtSess *ai.Session
	if a.ai.mgr != nil {
		if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil {
			rtSess = rt.Session
		}
	}
	return a.handleMCPSlashCommand(rtSess, sess, args)
}

func (a *App) dismissMCPIncident(cardKey string, seq uint64) {
	if a.ai.mcp.dismissedIncidents == nil {
		a.ai.mcp.dismissedIncidents = make(map[string]uint64)
	}
	a.ai.mcp.dismissedIncidents[cardKey] = seq
	if a.ai.mcp.openOverflowCard == cardKey {
		a.ai.mcp.openOverflowCard = ""
	}
	if a.ai.mcp.lastOverflowCard == cardKey {
		a.ai.mcp.lastOverflowCard = ""
	}
}

func (a *App) isMCPIncidentDismissed(cardKey string, seq uint64) bool {
	if a.ai.mcp.dismissedIncidents == nil {
		return false
	}
	dismissedSeq, ok := a.ai.mcp.dismissedIncidents[cardKey]
	return ok && dismissedSeq == seq
}

// aiMCPStatusPill renders the compact MCP status pill inside the AI composer's
// bottom toolbar. Clicking toggles the floating /mcp popover without disturbing
// pending approvals.
func (a *App) aiMCPStatusPill(c *ui.Context, p theme.Palette, sess ai.Session) {
	if a.ai.mgr == nil || sess.ID == "" {
		return
	}
	kind, _, _ := a.mcpBackendInfo(sess)
	snap := a.ai.mgr.MCPSnapshot(sess.ID)

	narrow := a.ai.width > 0 && a.ai.width < mcpNarrowSidebarBreakpoint
	label, tip, tone := formatMCPStatusPill(snap, kind, narrow)

	dotCol := p.Success
	txtCol := p.TextMuted
	bgCol := p.GroupBg
	borderCol := p.Border
	switch tone {
	case "warning":
		dotCol = p.Warning
		txtCol = p.Warning
		bgCol = p.Warning.Alpha(0.14)
		borderCol = p.Warning.Alpha(0.45)
	case "accent":
		dotCol = p.Accent
		txtCol = p.Accent
		bgCol = p.Accent.Alpha(0.12)
		borderCol = p.Accent.Alpha(0.38)
	case "muted":
		dotCol = p.TextDim
		txtCol = p.TextMuted
		bgCol = p.GroupBg
		borderCol = p.Border
	default:
		if kind != ai.BackendOpenAICompat && len(snap.Servers) == 0 {
			dotCol = p.TextDim
		}
	}

	pill := ui.Row(c.Key("ai-mcp-status-pill")).Height(22).Padding(0, 6).Gap(4).
		AlignItems(ui.Center).Radius(5).MinWidth(0).Shrink(1).Cursor(ui.CursorPointer).
		Role(ui.RoleButton).Label(label).Tooltip(tip).
		Background(bgCol).BorderWidth(1).BorderColor(borderCol)
	if narrow {
		pill.MaxWidth(92)
	}
	if a.ai.popover == "mcp" {
		pill.Background(p.Selected).BorderColor(p.AIViolet.Alpha(0.5))
	} else if pill.Hovered() {
		if tone == "warning" {
			pill.Background(p.Warning.Alpha(0.22))
		} else {
			pill.Background(p.Hover)
		}
	}
	pill.Children(func() {
		if a.ai.mcp.refreshingSession == sess.ID {
			loading.Arc(c, loading.Options{Size: 9.5, Color: p.AIViolet})
		} else {
			ui.Box(c).Width(5).Height(5).Radius(2.5).Background(dotCol).Shrink(0)
		}
		t := ui.Text(c, label).FontSize(10).TextColor(txtCol).MinWidth(0).SingleLine().Ellipsis("…")
		if tone == "warning" || tone == "accent" {
			t.Bold()
		}
	})
	if pill.Clicked() {
		if a.ai.popover == "mcp" {
			a.ai.popover = ""
		} else {
			a.ai.popover = "mcp"
			if a.ai.mcp.autoRefreshedSess == nil {
				a.ai.mcp.autoRefreshedSess = make(map[string]bool)
			}
			a.ai.mcp.autoRefreshedSess[sess.ID+"::"+sess.BackendID] = true
			a.refreshSessionMCPAsync(sess.ID)
		}
	}
}

type mcpRecoverySecondaryAction struct {
	key     string
	label   string
	a11y    string
	tooltip string
	onClick func()
}

// aiMCPRecoveryCards renders sticky multi-incident recovery cards pinned above
// the AI composer. Each active incident card is independently dismissible by
// (sessionID, serverName, errorKind, incidentSeq) and collapses secondary
// actions into an inline full-width tray when sidebar width < 340px.
func (a *App) aiMCPRecoveryCards(c *ui.Context, p theme.Palette, sess ai.Session, hasPending bool) {
	if a.ai.mgr == nil || sess.ID == "" {
		return
	}
	kind, _, _ := a.mcpBackendInfo(sess)
	if kind == ai.BackendOpenAICompat {
		return
	}
	snap := a.ai.mgr.MCPSnapshot(sess.ID)
	if len(snap.Servers) == 0 {
		return
	}

	var incidents []ai.MCPServerStatus
	for _, srv := range snap.Servers {
		if srv.Builtin || srv.ReservedConflict || srv.DisabledInProject || srv.Status == ai.MCPStatusDisabled {
			continue
		}
		isIncident := srv.Status == ai.MCPStatusNeedsAuth ||
			srv.Status == ai.MCPStatusAuthFailed ||
			srv.Status == ai.MCPStatusForbidden
		if !isIncident && srv.AuthOp == nil {
			continue
		}
		cardKey := mcpIncidentCardKey(sess.ID, srv)
		if srv.AuthOp == nil && a.isMCPIncidentDismissed(cardKey, srv.IncidentSeq) {
			continue
		}
		incidents = append(incidents, srv)
	}
	if len(incidents) == 0 {
		a.ai.mcp.openOverflowCard = ""
		a.ai.mcp.lastOverflowCard = ""
		return
	}

	narrow := a.ai.width > 0 && a.ai.width < mcpNarrowSidebarBreakpoint
	if !narrow && a.ai.mcp.openOverflowCard != "" {
		a.ai.mcp.openOverflowCard = ""
		a.ai.mcp.lastOverflowCard = ""
	}
	if narrow && a.ai.mcp.openOverflowCard != "" && !hasPending && a.ai.popover == "" && !a.hasBlockingModal() && c.Shortcut(0, ui.KeyEscape) {
		a.ai.mcp.lastOverflowCard = a.ai.mcp.openOverflowCard
		a.ai.mcp.openOverflowCard = ""
		a.ai.mcp.overflowHandle.Focus(c)
	}

	maxH := float32(220)
	if hasPending {
		maxH = 140
	}
	if _, winH := c.Size(); winH > 0 {
		if limit := winH * 0.28; limit < maxH {
			maxH = max(float32(96), limit)
		}
	}
	ui.Scroll(c.Key("ai-mcp-recovery-scroll")).FillWidth().MaxHeight(maxH).MinHeight(0).Shrink(1).
		TrackScroll(&a.ai.mcp.recoveryScroll).Children(func() {
		ui.Column(c.Key("ai-mcp-recovery-stack")).FillWidth().Children(func() {
			for _, item := range incidents {
				srv := item
				errKind := effectiveMCPErrorKind(srv)
				cardKey := mcpIncidentCardKey(sess.ID, srv)
				a.aiMCPRecoveryCard(c, p, sess, kind, srv, errKind, cardKey, narrow)
			}
		})
	})
}

func (a *App) aiMCPRecoveryCard(
	c *ui.Context,
	p theme.Palette,
	sess ai.Session,
	backendKind ai.BackendKind,
	srv ai.MCPServerStatus,
	errKind string,
	cardKey string,
	narrow bool,
) {
	accent := p.Warning
	cardBg := p.Warning.Alpha(0.07)
	borderCol := p.Warning.Alpha(0.55)
	icon := theme.IconAlert
	kindTag := a.tr("需授权", "Auth Required")
	desc := a.tr("该 MCP 服务 OAuth 授权已过期或未登录，完成后将自动复查会话状态。", "OAuth login expired or required. Session status will be verified after login.")

	authStarting := a.ai.mcp.pendingAuthStart[sess.ID+"::"+srv.Name]
	switch errKind {
	case ai.MCPErrorStaticHeader401:
		accent = p.Error
		cardBg = p.Error.Alpha(0.065)
		borderCol = p.Error.Alpha(0.55)
		icon = theme.IconErrorCircle
		kindTag = a.tr("凭据无效 401", "Invalid Header 401")
		desc = a.tr("该 MCP 使用静态 Header / Token 认证（非 OAuth），请更新配置中的凭据后重新应用。", "This MCP server uses static header/token authentication (not OAuth). Update credentials in Settings.")
	case ai.MCPErrorForbidden403:
		accent = p.Error
		cardBg = p.Error.Alpha(0.065)
		borderCol = p.Error.Alpha(0.55)
		icon = theme.IconErrorCircle
		kindTag = a.tr("权限不足 403", "Forbidden 403")
		desc = a.tr("当前账号缺少所需权限范围（HTTP 403），重新登录不会自动授予缺失权限。", "Missing required scopes (HTTP 403). Re-authenticating will not automatically grant missing scopes.")
	default:
		if srv.AuthOp != nil {
			if srv.AuthOp.Stage == "verifying" {
				kindTag = a.tr("复查中", "Verifying")
				desc = a.tr("步骤 2/2 复查中… 正在重连并校验 MCP 会话状态。", "Step 2/2 verifying… Reconnecting and checking MCP status.")
			} else {
				kindTag = a.tr("等待授权", "Authorizing")
				desc = a.tr("步骤 1/2 等待授权… 请在浏览器或终端中完成 OAuth 登录。", "Step 1/2 awaiting authorization… Complete OAuth login in browser or terminal.")
			}
		} else if authStarting {
			kindTag = a.tr("等待授权", "Authorizing")
			desc = a.tr("步骤 1/2 等待授权… 正在准备 MCP OAuth 登录。", "Step 1/2 awaiting authorization… Preparing MCP OAuth login.")
		} else if srv.Status == ai.MCPStatusAuthFailed {
			kindTag = a.tr("授权失败", "Auth Failed")
			desc = a.tr("OAuth 登录未完成或复查失败，请重新登录或切换在终端登录。", "OAuth login failed or verification did not succeed. Retry or login in terminal.")
		}
	}

	var secondary []mcpRecoverySecondaryAction
	switch errKind {
	case ai.MCPErrorStaticHeader401, ai.MCPErrorForbidden403:
		// Static header 401 and HTTP 403 MUST NEVER offer OAuth login.
		secondary = append(secondary, mcpRecoverySecondaryAction{
			key:     "dismiss",
			label:   a.tr("忽略此条", "Dismiss"),
			a11y:    fmt.Sprintf(a.tr("忽略 %s", "Dismiss %s"), srv.Name),
			tooltip: fmt.Sprintf(a.tr("忽略 %s 的此条异常提示", "Dismiss this notice for %s"), srv.Name),
			onClick: func() { a.dismissMCPIncident(cardKey, srv.IncidentSeq) },
		})
	default:
		if srv.AuthOp != nil {
			opCopy := *srv.AuthOp
			secondary = append(secondary, mcpRecoverySecondaryAction{
				key:     "cancel",
				label:   a.tr("取消授权", "Cancel Login"),
				a11y:    fmt.Sprintf(a.tr("取消 %s 授权", "Cancel login %s"), srv.Name),
				tooltip: a.tr("取消进行中的 OAuth 授权", "Cancel in-flight OAuth login"),
				onClick: func() { a.cancelMCPAuthFlow(sess.ID, opCopy) },
			})
		} else if !authStarting {
			if ok, _ := ai.CheckMCPActionCapability(srv, backendKind, "auth"); ok {
				secondary = append(secondary, mcpRecoverySecondaryAction{
					key:     "terminal",
					label:   a.tr("在终端登录", "Login in Terminal"),
					a11y:    fmt.Sprintf(a.tr("在终端登录 %s", "Login %s in terminal"), srv.Name),
					tooltip: fmt.Sprintf(a.tr("在内置终端中执行 %s OAuth 登录", "Run OAuth login for %s in terminal"), srv.Name),
					onClick: func() { a.startMCPAuthFlow(sess.ID, srv.Name, true) },
				})
			}
		}
		secondary = append(secondary, mcpRecoverySecondaryAction{
			key:     "dismiss",
			label:   a.tr("忽略此条", "Dismiss"),
			a11y:    fmt.Sprintf(a.tr("忽略 %s", "Dismiss %s"), srv.Name),
			tooltip: fmt.Sprintf(a.tr("忽略 %s 的此条异常提示", "Dismiss this notice for %s"), srv.Name),
			onClick: func() { a.dismissMCPIncident(cardKey, srv.IncidentSeq) },
		})
	}

	ui.Column(c.Key("ai-mcp-rec-"+cardKey)).FillWidth().Shrink(0).Padding(7, 10).Gap(4).
		Background(cardBg).BorderWidth(1, 0, 0, 0).BorderColor(borderCol).Children(func() {
		// Card Header: icon + server name (single-line ellipsis + tooltip) + kind pill
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			theme.DrawIcon(c, icon, 13, accent)
			ui.Text(c, srv.Name).Bold().FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).
				SingleLine().Ellipsis("…").Tooltip(srv.Name)
			ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(accent.Alpha(0.15)).Shrink(0).Children(func() {
				ui.Text(c, kindTag).FontSize(10).Bold().TextColor(accent).SingleLine()
			})
		})

		// Description copy
		ui.Text(c, desc).FillWidth().Wrap().FontSize(11).TextColor(p.TextMuted)

		// Missing scopes for HTTP 403
		if errKind == ai.MCPErrorForbidden403 && len(srv.MissingScopes) > 0 {
			ui.Row(c.Key("mcp-rec-scopes-" + cardKey)).FillWidth().Wrap().Gap(4).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("缺失权限：", "Missing scopes:")).FontSize(10.5).Bold().TextColor(p.Error).SingleLine()
				for i, sc := range srv.MissingScopes {
					ui.Row(c.Key(fmt.Sprintf("mcp-sc-%s-%d", cardKey, i))).Height(18).Padding(0, 6).Center().
						Radius(4).Background(p.Error.Alpha(0.12)).BorderWidth(1).BorderColor(p.Error.Alpha(0.32)).Children(func() {
						ui.Text(c, sc).Font("monospace").FontSize(10).TextColor(p.Error).SingleLine()
					})
				}
			})
		}

		// Sanitized error detail (if present and distinct)
		if detail := strings.TrimSpace(srv.ErrorDetail); detail != "" {
			ui.Text(c, detail).FillWidth().Wrap().FontSize(10).TextColor(p.TextDim)
		}

		// Actions row
		trayOpen := narrow && a.ai.mcp.openOverflowCard == cardKey
		ui.Row(c.Key("mcp-rec-actions-" + cardKey)).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			switch errKind {
			case ai.MCPErrorStaticHeader401:
				if mcpActionPillBtn(c, p, "mcp-rec-cred-"+cardKey, a.tr("更新凭据", "Update Credentials"), "", true, narrow) {
					a.ai.popover = ""
					a.openMCPServerSettingsSource(srv.Name, srv.ConfigPath, srv.Scope)
				}
			case ai.MCPErrorForbidden403:
				if mcpActionPillBtn(c, p, "mcp-rec-set-"+cardKey, a.tr("查看设置", "Open Settings"), "", true, narrow) {
					a.ai.popover = ""
					a.openMCPServerSettingsSource(srv.Name, srv.ConfigPath, srv.Scope)
				}
			default:
				if srv.AuthOp != nil || authStarting {
					stageLbl := a.tr("步骤 1/2 等待授权…", "Step 1/2 awaiting auth…")
					if srv.AuthOp != nil && srv.AuthOp.Stage == "verifying" {
						stageLbl = a.tr("步骤 2/2 复查中…", "Step 2/2 verifying…")
					}
					statusPill := ui.Row(c.Key("mcp-rec-prog-"+cardKey)).Height(24).Padding(0, 8).Gap(6).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.Warning.Alpha(0.16)).
						BorderWidth(1).BorderColor(p.Warning.Alpha(0.4))
					if narrow {
						statusPill.Grow(1).MinWidth(0)
					} else {
						statusPill.Shrink(0)
					}
					statusPill.Children(func() {
						loading.Arc(c, loading.Options{Size: 11, Color: p.Warning})
						ui.Text(c, stageLbl).FontSize(11).Bold().TextColor(p.Warning).MinWidth(0).SingleLine().Ellipsis("…")
					})
				} else {
					canAuth, authReason := ai.CheckMCPActionCapability(srv, backendKind, "auth")
					loginLbl := fmt.Sprintf(a.tr("登录 %s", "Login %s"), srv.Name)
					if canAuth {
						if mcpActionPillBtn(c, p, "mcp-rec-login-"+cardKey, loginLbl, loginLbl, true, narrow) {
							a.startMCPAuthFlow(sess.ID, srv.Name, false)
						}
					} else {
						if mcpActionPillBtn(c, p, "mcp-rec-open-set-"+cardKey, a.tr("查看设置", "Open Settings"), authReason, false, narrow) {
							a.ai.popover = ""
							a.openMCPServerSettingsSource(srv.Name, srv.ConfigPath, srv.Scope)
						}
					}
				}
			}

			if !narrow {
				ui.Box(c).Grow(1)
				for _, act := range secondary {
					sec := act
					btn := ui.Row(c.Key("mcp-rec-sec-"+cardKey+"-"+sec.key)).Height(24).Padding(0, 8).Center().Shrink(0).
						Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Role(ui.RoleButton).
						Label(sec.a11y).Tooltip(sec.tooltip).
						Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
					if btn.Hovered() {
						btn.Background(p.CurrentFile)
					}
					btn.Children(func() {
						ui.Text(c, sec.label).FontSize(11).TextColor(p.Text).SingleLine()
					})
					if btn.Clicked() {
						sec.onClick()
					}
				}
			} else if len(secondary) > 0 {
				moreBtn := ui.Row(c.Key("mcp-rec-more-" + cardKey)).Width(28).Height(24).Center().Shrink(0).
					Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Focusable().Role(ui.RoleButton).
					Label(a.tr("更多操作 ", "More actions ") + srv.Name).
					Tooltip(a.tr("展开次要操作", "More actions")).
					Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
				if trayOpen || (a.ai.mcp.openOverflowCard == "" && a.ai.mcp.lastOverflowCard == cardKey) {
					moreBtn.Bind(&a.ai.mcp.overflowHandle)
				}
				if trayOpen {
					moreBtn.Background(p.Selected).BorderColor(p.Accent.Alpha(0.5))
				} else if moreBtn.Hovered() {
					moreBtn.Background(p.CurrentFile)
				}
				moreBtn.Children(func() {
					ui.Text(c, "⋯").FontSize(13).Bold().TextColor(p.Text).SingleLine()
				})
				if moreBtn.Clicked() {
					if trayOpen {
						a.ai.mcp.openOverflowCard = ""
					} else {
						a.ai.mcp.openOverflowCard = cardKey
						a.ai.mcp.lastOverflowCard = cardKey
					}
				}
			}
		})

		// P2-1: Narrow (<340px) inline collapsible secondary action tray INSIDE the card
		// (full card width, zero horizontal clipping at 300px).
		if trayOpen && len(secondary) > 0 {
			ui.Column(c.Key("mcp-rec-tray-" + cardKey)).FillWidth().Padding(6).Gap(4).
				Radius(5).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				for _, act := range secondary {
					sec := act
					row := ui.Row(c.Key("mcp-rec-tray-act-"+cardKey+"-"+sec.key)).FillWidth().Height(26).Padding(0, 8).Gap(6).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
						Role(ui.RoleButton).Label(sec.a11y).Tooltip(sec.tooltip)
					if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						if sec.key == "terminal" {
							theme.DrawIcon(c, theme.IconTerm, 11.5, p.TextMuted)
						}
						ui.Text(c, sec.label).FontSize(11).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					})
					if row.Clicked() {
						a.ai.mcp.openOverflowCard = ""
						sec.onClick()
					}
				}
			})
		}
	})
}

func mcpActionPillBtn(c *ui.Context, p theme.Palette, key, label, tip string, primary, expand bool) bool {
	btn := ui.Row(c.Key(key)).Height(24).Padding(0, 10).Gap(5).Center().
		Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label).
		Transition(theme.HoverTransition())
	if tip != "" {
		btn.Tooltip(tip)
	}
	if expand {
		btn.Grow(1).MinWidth(0)
	} else {
		btn.Shrink(1).MinWidth(0).MaxWidth(200)
	}
	fg := p.Text
	if primary {
		btn.Background(p.AccentFill)
		if btn.Hovered() {
			btn.Background(p.Accent)
		}
		fg = p.OnAccent
	} else {
		btn.Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
		if btn.Hovered() {
			btn.Background(p.CurrentFile)
		}
	}
	btn.Children(func() {
		txt := ui.Text(c, label).FontSize(11).TextColor(fg).MinWidth(0).SingleLine().Ellipsis("…")
		if primary {
			txt.Bold()
		}
	})
	return btn.Clicked()
}

// aiMCPPopover renders the floating glass /mcp popover inside the AI sidebar.
func (a *App) aiMCPPopover(c *ui.Context, p theme.Palette, sess ai.Session) {
	if a.ai.mgr == nil {
		a.ai.popover = ""
		return
	}
	// Close only the read-only /mcp popover on Esc even while a pending approval
	// card is visible (ai_sidebar.go yields Escape when pending != nil && popover != "").
	if !a.hasBlockingModal() && c.Shortcut(0, ui.KeyEscape) {
		a.ai.popover = ""
		return
	}

	kind, isCodexACP, _ := a.mcpBackendInfo(sess)
	snap := a.ai.mgr.MCPSnapshot(sess.ID)

	counts := summarizeMCPSnapshot(snap)
	isRefreshing := a.ai.mcp.refreshingSession == sess.ID

	ui.Box(c.Key("ai-mcp-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-mcp-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}

		ui.Column(c.Key("ai-mcp-pop")).Absolute().Bottom(44).Left(8).Right(8).MaxHeight(430).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, 0.28)).Clip().Children(func() {
			// Header: Title + honest summary badge + Refresh / Settings / Close
			ui.Row(c.Key("ai-mcp-pop-hdr")).FillWidth().Padding(8, 10).Gap(6).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, a.tr("MCP 服务器", "MCP Servers")).FontSize(12).Bold().TextColor(p.Text).SingleLine()
						if isRefreshing {
							loading.Arc(c, loading.Options{Size: 10.5, Color: p.AIViolet})
						}
					})
					ui.Text(c, formatMCPHeaderSummary(counts, kind)).FontSize(10).TextColor(p.TextMuted).
						SingleLine().Ellipsis("…").Tooltip(formatMCPHeaderSummary(counts, kind))
				})
				if wincIconBtn(c, p, "ai-mcp-refresh", theme.IconRefresh, 22, false, isRefreshing, a.tr("刷新 MCP 状态", "Refresh MCP status")) {
					a.refreshSessionMCPAsync(sess.ID)
				}
				if wincIconBtn(c, p, "ai-mcp-settings", theme.IconGear, 22, false, false, a.tr("打开 MCP 管理设置", "Open MCP settings")) {
					a.ai.popover = ""
					a.openSettings("mcp")
				}
				if wincIconBtn(c, p, "ai-mcp-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.ai.popover = ""
				}
			})

			// Backend-specific honest notice strip
			a.aiMCPPopoverNotice(c, p, sess, snap, kind, isCodexACP)

			// Scrollable server list
			ui.Scroll(c.Key("ai-mcp-scroll")).Grow(1).FillWidth().MaxHeight(270).TrackScroll(&a.ai.mcp.scroll).Children(func() {
				ui.Column(c).FillWidth().Padding(6).Gap(5).Children(func() {
					if len(snap.Servers) == 0 {
						ui.Column(c).FillWidth().Padding(18, 10).Center().Gap(4).Children(func() {
							ui.Text(c, a.tr("暂未发现 MCP 服务器", "No MCP servers found")).FontSize(11.5).Bold().TextColor(p.TextMuted)
							ui.Text(c, a.tr("点击右上角刷新，或前往设置管理外部 MCP 配置。", "Refresh or open Settings to manage external MCP configs.")).
								FontSize(10).TextColor(p.TextDim).Wrap()
						})
						return
					}
					for _, item := range snap.Servers {
						a.aiMCPServerRow(c, p, sess, kind, isCodexACP, item)
					}
				})
			})

			// Footer: backend-accurate command hint + Settings › 管理与分发
			ui.Row(c.Key("ai-mcp-pop-ftr")).FillWidth().Padding(7, 10).Gap(6).AlignItems(ui.Center).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				hint := a.tr("/mcp auth <名称> · /mcp reconnect <名称>", "/mcp auth <name> · /mcp reconnect <name>")
				switch {
				case kind == ai.BackendOpenAICompat:
					hint = a.tr("直连 API 外部 MCP 归属 M3", "Direct API external MCP is planned for M3")
				case kind == ai.BackendACP && isCodexACP:
					hint = a.tr("Codex 仅支持无参 /mcp reconnect", "Codex only supports bare /mcp reconnect")
				case kind == ai.BackendACP:
					hint = "/mcp status · /mcp settings"
				}
				ui.Text(c, hint).FontSize(9.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(hint)
				if wincPillBtn(c, p, "ai-mcp-manage-btn", a.tr("设置 › 管理与分发", "Settings › Manage"), false) {
					a.ai.popover = ""
					a.openSettings("mcp")
				}
			})
		})
	})
}

func formatMCPHeaderSummary(counts mcpSummaryCounts, kind ai.BackendKind) string {
	if kind == ai.BackendOpenAICompat {
		conn, total := counts.Connected, counts.EnabledTotal
		if total == 0 {
			conn, total = 1, 1
		}
		return fmt.Sprintf("已连接 %d/%d · 仅内置 gode", conn, total)
	}
	parts := []string{fmt.Sprintf("已连接 %d/%d", counts.Connected, counts.EnabledTotal)}
	if counts.Errors > 0 {
		parts = append(parts, fmt.Sprintf("%d 异常", counts.Errors))
	}
	if counts.NeedsReload > 0 {
		parts = append(parts, fmt.Sprintf("%d 待重载", counts.NeedsReload))
	}
	if counts.UnknownPending > 0 {
		parts = append(parts, fmt.Sprintf("%d 未知", counts.UnknownPending))
	}
	if counts.Disabled > 0 {
		parts = append(parts, fmt.Sprintf("%d 已停用", counts.Disabled))
	}
	if counts.Conflicts > 0 {
		parts = append(parts, fmt.Sprintf("%d 已隔离", counts.Conflicts))
	}
	return strings.Join(parts, " · ")
}

func (a *App) aiMCPPopoverNotice(c *ui.Context, p theme.Palette, sess ai.Session, snap ai.MCPSessionSnapshot, kind ai.BackendKind, isCodexACP bool) {
	switch {
	case kind == ai.BackendOpenAICompat:
		ui.Row(c.Key("ai-mcp-notice-direct")).FillWidth().Padding(6, 10).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconInfo, 11.5, p.TextMuted)
			ui.Text(c, a.tr("直连 API 原生外部 MCP 客户端归属 M3；当前仅内置 gode 可用。", "Direct API native external MCP client is planned for M3; only built-in gode is active now.")).
				FontSize(10).TextColor(p.TextMuted).Grow(1).MinWidth(0).Wrap()
		})
	case kind == ai.BackendACP && isCodexACP:
		ui.Column(c.Key("ai-mcp-notice-codex")).FillWidth().Padding(6, 10).Gap(5).
			Background(p.Accent.Alpha(0.08)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("Codex 列表仅反映配置（非实时在线）；M1 不写盘停用。", "Codex list reflects config only (not live status); M1 does not write config to disable.")).
					FontSize(10).TextColor(p.TextMuted).Grow(1).MinWidth(0).Wrap()
				reloadBusy := a.ai.mcp.busyOps[sess.ID+"::*"] != ""
				lbl := a.tr("↻ 重载 Codex MCP", "↻ Reload Codex MCP")
				if reloadBusy {
					lbl = a.tr("重载中…", "Reloading…")
				}
				btn := ui.Row(c.Key("ai-mcp-codex-reload")).Height(22).Padding(0, 8).Center().Shrink(0).
					Radius(5).Background(p.Accent.Alpha(0.16)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.4)).
					Role(ui.RoleButton).Label(lbl).
					Tooltip(a.tr("执行无参 /mcp reconnect，重载同一 Codex App Server 实例下全部会话的 MCP", "Run bare /mcp reconnect to reload MCP for all sessions in this Codex App Server"))
				if !reloadBusy {
					btn.Cursor(ui.CursorPointer)
					if btn.Hovered() {
						btn.Background(p.Accent.Alpha(0.25))
					}
				} else {
					btn.Disabled(true)
				}
				btn.Children(func() {
					ui.Text(c, lbl).FontSize(10).Bold().TextColor(p.Accent).SingleLine()
				})
				if !reloadBusy && btn.Clicked() {
					a.reconnectSessionMCPAsync(sess.ID, "")
				}
			})
			if snap.ACPCaps.Probed {
				httpTxt := "HTTP ✗"
				if snap.ACPCaps.HTTP {
					httpTxt = "HTTP ✓"
				}
				sseTxt := "SSE ✗"
				if snap.ACPCaps.SSE {
					sseTxt = "SSE ✓"
				}
				ui.Textf(c, a.tr("已协商传输能力：%s · %s", "Negotiated transports: %s · %s"), httpTxt, sseTxt).
					FontSize(9.5).TextColor(p.TextDim).SingleLine()
			}
		})
	case kind == ai.BackendACP:
		ui.Row(c.Key("ai-mcp-notice-acp")).FillWidth().Padding(6, 10).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconInfo, 11.5, p.TextMuted)
			ui.Text(c, a.tr("当前 ACP 适配器仅展示已知 MCP 状态；原生重载仅支持 Codex ACP。", "Current ACP adapter shows known MCP state; native reload is Codex ACP only.")).
				FontSize(10).TextColor(p.TextMuted).Grow(1).MinWidth(0).Wrap()
		})
	case kind == ai.BackendClaudeCLI && !snap.ActiveProc:
		ui.Row(c.Key("ai-mcp-notice-claude-static")).FillWidth().Padding(5, 10).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconInfo, 11, p.TextDim)
			ui.Text(c, a.tr("当前无活跃 Claude 会话进程，列表来自静态配置（待会话连接）。", "No live Claude subprocess yet; showing static config (pending connection).")).
				FontSize(9.5).TextColor(p.TextDim).Grow(1).MinWidth(0).Wrap()
		})
	}

	if snap.LastError != "" {
		ui.Row(c.Key("ai-mcp-notice-err")).FillWidth().Padding(5, 10).Gap(6).AlignItems(ui.Center).
			Background(p.Warning.Alpha(0.1)).BorderWidth(0, 0, 1, 0).BorderColor(p.Warning.Alpha(0.35)).Children(func() {
			theme.DrawIcon(c, theme.IconAlert, 11, p.Warning)
			ui.Text(c, snap.LastError).FontSize(9.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
		})
	}
}

func mcpServerStatusDisplay(srv ai.MCPServerStatus, p theme.Palette) (label string, col ui.Color) {
	if srv.ReservedConflict || srv.Status == ai.MCPStatusReservedConflict {
		return "冲突已隔离", p.Error
	}
	if srv.DisabledInProject || srv.Status == ai.MCPStatusDisabled {
		return "已停用", p.TextDim
	}
	switch srv.Status {
	case ai.MCPStatusConnected:
		return "已连接", p.Success
	case ai.MCPStatusNeedsAuth:
		return "需授权", p.Warning
	case ai.MCPStatusAuthFailed:
		if effectiveMCPErrorKind(srv) == ai.MCPErrorStaticHeader401 {
			return "凭据无效 401", p.Error
		}
		return "授权失败", p.Error
	case ai.MCPStatusForbidden:
		return "权限不足 403", p.Error
	case ai.MCPStatusNeedsReload:
		return "待重载", p.Warning
	case ai.MCPStatusAuthorizedPendingReload:
		return "已授权 · 待重载", p.Accent
	case ai.MCPStatusConfiguredUnknown:
		return "已配置 · 连接未知", p.TextMuted
	case ai.MCPStatusPending:
		return "待会话连接", p.TextMuted
	case ai.MCPStatusFailed:
		return "连接失败", p.Error
	default:
		if strings.TrimSpace(srv.Status) != "" {
			return srv.Status, p.TextMuted
		}
		return "待会话连接", p.TextMuted
	}
}

func (a *App) aiMCPServerRow(
	c *ui.Context,
	p theme.Palette,
	sess ai.Session,
	kind ai.BackendKind,
	isCodexACP bool,
	srv ai.MCPServerStatus,
) {
	rowKey := fmt.Sprintf("%s::%t::%t::%s", sess.ID, srv.Builtin, srv.ReservedConflict, srv.Name)
	toolKey := sess.ID + "::" + srv.Name
	if srv.ReservedConflict {
		toolKey += "::conflict"
	}
	expanded := a.ai.mcp.expandedTools[toolKey]
	statusLabel, statusCol := mcpServerStatusDisplay(srv, p)
	isDisabled := srv.DisabledInProject || srv.Status == ai.MCPStatusDisabled
	isConflict := srv.ReservedConflict || srv.Status == ai.MCPStatusReservedConflict
	busy := a.ai.mcp.busyOps[sess.ID+"::"+srv.Name]

	subParts := make([]string, 0, 3)
	if sc := strings.TrimSpace(srv.Scope); sc != "" {
		subParts = append(subParts, sc)
	}
	if tr := strings.TrimSpace(srv.Transport); tr != "" {
		subParts = append(subParts, tr)
	}
	if busy != "" {
		subParts = append(subParts, busy)
	} else {
		subParts = append(subParts, statusLabel)
	}
	subtitle := strings.Join(subParts, " · ")

	ui.Column(c.Key("ai-mcp-row-"+rowKey)).FillWidth().Padding(6, 8).Gap(5).
		Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			// Status dot
			ui.Box(c).Width(6).Height(6).Radius(3).Background(statusCol).Shrink(0)

			// Clickable info column toggles expandable tool & config drawer
			infoBtn := ui.Row(c.Key("ai-mcp-exp-" + rowKey)).Grow(1).MinWidth(0).Gap(5).AlignItems(ui.Center).
				Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(a.tr("展开详情 ", "Inspect ") + srv.Name)
			infoBtn.Children(func() {
				chev := theme.IconChevR
				if expanded {
					chev = theme.IconChevD
				}
				theme.DrawIcon(c, chev, 9, p.TextDim)
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, srv.Name).FontSize(11.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…").Tooltip(srv.Name)
					ui.Text(c, subtitle).FontSize(9.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…").Tooltip(subtitle)
				})
			})
			if infoBtn.Clicked() {
				if a.ai.mcp.expandedTools == nil {
					a.ai.mcp.expandedTools = make(map[string]bool)
				}
				a.ai.mcp.expandedTools[toolKey] = !expanded
			}

			// Right-side capability-gated controls
			ui.Row(c).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
				switch {
				case srv.Builtin:
					ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(p.Success.Alpha(0.15)).Children(func() {
						ui.Text(c, a.tr("内置", "Built-in")).FontSize(9.5).Bold().TextColor(p.Success).SingleLine()
					})

				case isConflict:
					ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(p.Error.Alpha(0.15)).
						Tooltip(srv.ErrorDetail).Children(func() {
						ui.Text(c, a.tr("已隔离", "Quarantined")).FontSize(9.5).Bold().TextColor(p.Error).SingleLine()
					})

				case kind == ai.BackendOpenAICompat:
					// Direct API M1 hides external auth/reconnect/toggle buttons.

				default:
					authOK, _ := ai.CheckMCPActionCapability(srv, kind, "auth")
					reconnectOK, _ := ai.CheckMCPActionCapability(srv, kind, "reconnect")
					toggleOK, toggleReason := ai.CheckMCPActionCapability(srv, kind, "toggle-disable")
					errKind := effectiveMCPErrorKind(srv)
					authStarting := a.ai.mcp.pendingAuthStart[sess.ID+"::"+srv.Name]

					if srv.AuthOp != nil || authStarting {
						stageTxt := a.tr("授权中", "Auth…")
						if srv.AuthOp != nil && srv.AuthOp.Stage == "verifying" {
							stageTxt = a.tr("复查中", "Check…")
						}
						ui.Row(c).Height(20).Padding(0, 5).Gap(4).AlignItems(ui.Center).Radius(4).
							Background(p.Warning.Alpha(0.14)).Children(func() {
							loading.Arc(c, loading.Options{Size: 9.5, Color: p.Warning})
							ui.Text(c, stageTxt).FontSize(9.5).Bold().TextColor(p.Warning).SingleLine()
						})
						if srv.AuthOp != nil {
							opCopy := *srv.AuthOp
							if wincIconBtn(c, p, "ai-mcp-cancel-"+rowKey, theme.IconClose, 18, false, false, a.tr("取消授权", "Cancel login")) {
								a.cancelMCPAuthFlow(sess.ID, opCopy)
							}
						}
					} else if errKind == ai.MCPErrorStaticHeader401 {
						if mcpCompactBtn(c, p, "ai-mcp-cred-"+rowKey, a.tr("改凭据", "Creds"), p.Warning, a.tr("前往设置更新静态 Header/Token 凭据", "Update static header credentials in Settings")) {
							a.ai.popover = ""
							a.openMCPServerSettingsSource(srv.Name, srv.ConfigPath, srv.Scope)
						}
					} else if errKind == ai.MCPErrorForbidden403 || srv.Status == ai.MCPStatusForbidden {
						if mcpCompactBtn(c, p, "ai-mcp-403-"+rowKey, a.tr("查看设置", "Settings"), p.Error, a.tr("HTTP 403 权限不足，查看配置与缺失权限范围", "HTTP 403 forbidden; inspect scopes in Settings")) {
							a.ai.popover = ""
							a.openMCPServerSettingsSource(srv.Name, srv.ConfigPath, srv.Scope)
						}
					} else if authOK && (srv.Status == ai.MCPStatusNeedsAuth || srv.Status == ai.MCPStatusAuthFailed || isCodexACP) {
						if mcpCompactBtn(c, p, "ai-mcp-auth-"+rowKey, a.tr("登录", "Login"), p.Accent, fmt.Sprintf(a.tr("OAuth 登录 %s", "OAuth login %s"), srv.Name)) {
							a.startMCPAuthFlow(sess.ID, srv.Name, false)
						}
					}

					// Per-server hot reconnect ONLY for Claude when allowed.
					if kind == ai.BackendClaudeCLI && reconnectOK {
						recTip := fmt.Sprintf(a.tr("热重连 %s", "Reconnect %s"), srv.Name)
						if wincIconBtn(c, p, "ai-mcp-rec-"+rowKey, theme.IconRefresh, 20, false, busy != "", recTip) {
							a.reconnectSessionMCPAsync(sess.ID, srv.Name)
						}
					}

					// Claude project disable switch vs Codex M1 read-only badge.
					if kind == ai.BackendClaudeCLI && toggleOK {
						sessID := sess.ID
						srvName := srv.Name
						wasDisabled := isDisabled
						srvEnabled := !wasDisabled
						toggleLabel := a.tr("在此项目停用", "Disable in project")
						if wasDisabled {
							toggleLabel = a.tr("在此项目启用", "Enable in project")
						}
						toggleTip := fmt.Sprintf("%s · %s", toggleLabel, a.tr("持久化到 projects[path].disabledMcpServers", "Persists to projects[path].disabledMcpServers"))
						sw := ui.Switch(c.Key("ai-mcp-sw-"+rowKey), &srvEnabled).
							Label(toggleLabel + " " + srvName).
							Tooltip(toggleTip).
							Disabled(busy != "")
						sw.OnClick(func() {
							a.toggleSessionMCPAsync(sessID, srvName, wasDisabled)
						})
					} else if kind == ai.BackendACP {
						roTip := toggleReason
						if roTip == "" {
							roTip = a.tr("M1 阶段 Codex 配置只读，不写盘停用", "Codex config is read-only in M1")
						}
						ui.Row(c).Height(18).Padding(0, 5).Center().Radius(4).Background(p.Hover).Tooltip(roTip).Children(func() {
							ui.Text(c, a.tr("只读", "Read-only")).FontSize(9.5).TextColor(p.TextDim).SingleLine()
						})
					}
				}
			})
		})

		// Expandable tool & metadata drawer
		if expanded {
			ui.Column(c.Key("ai-mcp-drawer-"+rowKey)).FillWidth().Padding(6, 4, 2, 14).Gap(5).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				if cfg := strings.TrimSpace(srv.ConfigPath); cfg != "" {
					ui.Textf(c, a.tr("配置路径：%s", "Config: %s"), cfg).FontSize(9.5).TextColor(p.TextDim).
						SingleLine().Ellipsis("…").Tooltip(cfg)
				}
				if len(srv.MissingScopes) > 0 {
					ui.Textf(c, a.tr("缺失权限：%s", "Missing scopes: %s"), strings.Join(srv.MissingScopes, ", ")).
						FontSize(9.5).TextColor(p.Error).FillWidth().Wrap()
				}
				if detail := strings.TrimSpace(srv.ErrorDetail); detail != "" {
					ui.Text(c, detail).FontSize(9.5).TextColor(p.Warning).FillWidth().Wrap()
				}
				if len(srv.Tools) > 0 {
					ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
						for i, tn := range srv.Tools {
							ui.Row(c.Key(fmt.Sprintf("ai-mcp-t-%s-%d", rowKey, i))).Height(18).Padding(0, 6).Center().
								Radius(4).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
								ui.Text(c, tn).Font("monospace").FontSize(9.5).TextColor(p.TextMuted).SingleLine()
							})
						}
					})
				} else {
					ui.Text(c, a.tr("暂无已上报工具列表（会话连接后自动展示）", "No reported tools yet (shown once connected)")).
						FontSize(9.5).TextColor(p.TextDim).Wrap()
				}
				ui.Text(c, a.tr("注：工具 ReadOnlyHint 仅用于界面展示，不替代 Gode 执行审批策略。", "Note: ReadOnlyHint is display-only and never bypasses Gode approval policy.")).
					FontSize(9).TextColor(p.TextDim).FillWidth().Wrap()

				// Secondary drawer actions (e.g. terminal login when OAuth is allowed)
				if ok, _ := ai.CheckMCPActionCapability(srv, kind, "auth"); ok && !srv.Builtin && !isConflict && srv.AuthOp == nil && !a.ai.mcp.pendingAuthStart[sess.ID+"::"+srv.Name] {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						if wincPillBtn(c, p, "ai-mcp-term-login-"+rowKey, a.tr("在终端登录", "Login in Terminal"), false) {
							a.startMCPAuthFlow(sess.ID, srv.Name, true)
						}
					})
				}
			})
		}
	})
}

func mcpCompactBtn(c *ui.Context, p theme.Palette, key, label string, tint ui.Color, tip string) bool {
	btn := ui.Row(c.Key(key)).Height(20).Padding(0, 7).Center().Shrink(0).Radius(4).
		Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label).Tooltip(tip).
		Background(tint.Alpha(0.15)).BorderWidth(1).BorderColor(tint.Alpha(0.38))
	if btn.Hovered() {
		btn.Background(tint.Alpha(0.24))
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(9.5).Bold().TextColor(tint).SingleLine()
	})
	return btn.Clicked()
}

// findExactMCPServer looks up a server by exact case-sensitive name in servers.
// It returns (srv, found, ambiguous, caseHint).
func findExactMCPServer(servers []ai.MCPServerStatus, name string) (srv ai.MCPServerStatus, found bool, ambiguous bool, caseHint string) {
	var exact []ai.MCPServerStatus
	for _, s := range servers {
		if s.Name == name {
			exact = append(exact, s)
		} else if caseHint == "" && strings.EqualFold(s.Name, name) {
			caseHint = s.Name
		}
	}
	if len(exact) == 0 {
		return ai.MCPServerStatus{}, false, false, caseHint
	}
	if len(exact) == 1 {
		return exact[0], true, false, ""
	}
	// If both builtin `gode` and external reserved-conflict `gode` exist, prefer
	// the conflict entry for external commands so capability checks report the
	// exact quarantine reason; otherwise flag ambiguity.
	var nonBuiltin []ai.MCPServerStatus
	for _, s := range exact {
		if !s.Builtin {
			nonBuiltin = append(nonBuiltin, s)
		}
	}
	if len(nonBuiltin) == 1 {
		return nonBuiltin[0], true, false, ""
	}
	return ai.MCPServerStatus{}, false, true, ""
}

// handleMCPSlashCommand routes `/mcp ...` locally and always returns true so
// unknown or invalid `/mcp` subcommands are NEVER forwarded to the LLM.
func (a *App) handleMCPSlashCommand(sess *ai.Session, snap ai.Session, args string) bool {
	sub, targetName := ai.ParseMCPSubcommand(args)
	kind, isCodexACP, _ := a.mcpBackendInfo(snap)

	switch sub {
	case "", "status":
		a.ai.popover = "mcp"
		if a.ai.mcp.autoRefreshedSess == nil {
			a.ai.mcp.autoRefreshedSess = make(map[string]bool)
		}
		a.ai.mcp.autoRefreshedSess[snap.ID+"::"+snap.BackendID] = true
		a.refreshSessionMCPAsync(snap.ID)
		return true

	case "settings":
		a.ai.popover = ""
		if targetName != "" {
			var cfgPath, scope string
			if a.ai.mgr != nil && snap.ID != "" {
				mcpSnap := a.ai.mgr.MCPSnapshot(snap.ID)
				if srv, found, ambiguous, _ := findExactMCPServer(mcpSnap.Servers, targetName); found && !ambiguous && !srv.Builtin {
					cfgPath = srv.ConfigPath
					scope = srv.Scope
				}
			}
			a.openMCPServerSettingsSource(targetName, cfgPath, scope)
		} else {
			a.openSettings("mcp")
		}
		return true

	case "auth":
		if kind == ai.BackendOpenAICompat {
			_, reason := ai.CheckMCPActionCapability(ai.MCPServerStatus{Name: targetName}, kind, "auth")
			a.statusMsg = reason
			a.notifyToast(a.tr("不支持外部 MCP 授权", "MCP Auth Unavailable"), reason, "warning")
			return true
		}
		if targetName == "" {
			a.statusMsg = a.tr("请指定要授权的 MCP 服务名，例如 /mcp auth devops", "Specify an MCP server name, e.g. /mcp auth devops")
			a.notifyToast(a.tr("缺少 MCP 服务名", "Missing MCP Server Name"), a.statusMsg, "warning")
			return true
		}
		mcpSnap := a.ai.mgr.MCPSnapshot(snap.ID)
		srv, found, ambiguous, caseHint := findExactMCPServer(mcpSnap.Servers, targetName)
		if ambiguous {
			a.statusMsg = fmt.Sprintf(a.tr("存在多个同名 MCP 服务 %q，请先在设置中解决冲突", "Ambiguous MCP server %q"), targetName)
			a.notifyToast(a.tr("MCP 服务名存在歧义", "Ambiguous MCP Server"), a.statusMsg, "warning")
			return true
		}
		if !found {
			if caseHint != "" {
				a.statusMsg = fmt.Sprintf(a.tr("未找到完全匹配的 MCP 服务 %q（区分大小写；是否指 %q？）", "Exact MCP server %q not found (did you mean %q?)"), targetName, caseHint)
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("未找到名为 %q 的 MCP 服务，请先执行 /mcp 刷新列表", "MCP server %q not found; run /mcp to refresh"), targetName)
			}
			a.notifyToast(a.tr("未找到 MCP 服务", "MCP Server Not Found"), a.statusMsg, "warning")
			return true
		}
		if ok, reason := ai.CheckMCPActionCapability(srv, kind, "auth"); !ok {
			a.statusMsg = reason
			a.notifyToast(a.tr("无法执行 MCP 授权", "Cannot Authenticate MCP"), reason, "warning")
			return true
		}
		a.startMCPAuthFlow(snap.ID, srv.Name, false)
		return true

	case "reconnect":
		if kind == ai.BackendOpenAICompat {
			_, reason := ai.CheckMCPActionCapability(ai.MCPServerStatus{Name: targetName}, kind, "reconnect")
			a.statusMsg = reason
			a.notifyToast(a.tr("暂不支持外部 MCP 重连", "MCP Reconnect Unavailable"), reason, "warning")
			return true
		}
		if kind == ai.BackendACP {
			if targetName != "" {
				// Codex `/mcp reconnect` does not accept a server name: refuse with ZERO side effects.
				reason := a.tr("Codex ACP 的 /mcp reconnect 不接收服务名，请直接运行无参 /mcp reconnect 重载 App Server 全部会话的 MCP", "Codex /mcp reconnect does not accept a server name; run bare /mcp reconnect to reload all App Server sessions")
				a.statusMsg = reason
				a.notifyToast(a.tr("已拒绝带服务名重连", "Named Reconnect Refused"), reason, "warning")
				return true
			}
			if !isCodexACP {
				reason := a.tr("当前 ACP 适配器不支持原生 /mcp reconnect 重载", "Current ACP adapter does not support native /mcp reconnect")
				a.statusMsg = reason
				a.notifyToast(a.tr("不支持 MCP 重载", "MCP Reload Unavailable"), reason, "warning")
				return true
			}
			a.reconnectSessionMCPAsync(snap.ID, "")
			return true
		}
		if kind == ai.BackendClaudeCLI {
			if targetName == "" {
				a.statusMsg = a.tr("请指定需要重连的 MCP 服务名，例如 /mcp reconnect devops", "Specify an MCP server name, e.g. /mcp reconnect devops")
				a.notifyToast(a.tr("缺少 MCP 服务名", "Missing MCP Server Name"), a.statusMsg, "warning")
				return true
			}
			mcpSnap := a.ai.mgr.MCPSnapshot(snap.ID)
			srv, found, ambiguous, caseHint := findExactMCPServer(mcpSnap.Servers, targetName)
			if ambiguous {
				a.statusMsg = fmt.Sprintf(a.tr("存在多个同名 MCP 服务 %q，请先在设置中解决冲突", "Ambiguous MCP server %q"), targetName)
				a.notifyToast(a.tr("MCP 服务名存在歧义", "Ambiguous MCP Server"), a.statusMsg, "warning")
				return true
			}
			if !found {
				if caseHint != "" {
					a.statusMsg = fmt.Sprintf(a.tr("未找到完全匹配的 MCP 服务 %q（区分大小写；是否指 %q？）", "Exact MCP server %q not found (did you mean %q?)"), targetName, caseHint)
				} else {
					a.statusMsg = fmt.Sprintf(a.tr("未找到名为 %q 的 MCP 服务，请先执行 /mcp 刷新列表", "MCP server %q not found; run /mcp to refresh"), targetName)
				}
				a.notifyToast(a.tr("未找到 MCP 服务", "MCP Server Not Found"), a.statusMsg, "warning")
				return true
			}
			if ok, reason := ai.CheckMCPActionCapability(srv, kind, "reconnect"); !ok {
				a.statusMsg = reason
				a.notifyToast(a.tr("无法重连 MCP 服务", "Cannot Reconnect MCP"), reason, "warning")
				return true
			}
			a.reconnectSessionMCPAsync(snap.ID, srv.Name)
			return true
		}
		a.statusMsg = a.tr("当前后端不支持 MCP 重连操作", "Current backend does not support MCP reconnect")
		a.notifyToast(a.tr("不支持 MCP 重连", "MCP Reconnect Unavailable"), a.statusMsg, "warning")
		return true

	case "disable", "enable":
		if kind != ai.BackendClaudeCLI {
			_, reason := ai.CheckMCPActionCapability(ai.MCPServerStatus{Name: targetName}, kind, "toggle-disable")
			a.statusMsg = reason
			a.notifyToast(a.tr("暂不支持停用/启用 MCP", "MCP Toggle Unavailable"), reason, "warning")
			return true
		}
		if targetName == "" {
			a.statusMsg = fmt.Sprintf(a.tr("请指定 MCP 服务名，例如 /mcp %s devops", "Specify an MCP server name, e.g. /mcp %s devops"), sub)
			a.notifyToast(a.tr("缺少 MCP 服务名", "Missing MCP Server Name"), a.statusMsg, "warning")
			return true
		}
		mcpSnap := a.ai.mgr.MCPSnapshot(snap.ID)
		srv, found, ambiguous, caseHint := findExactMCPServer(mcpSnap.Servers, targetName)
		if ambiguous {
			a.statusMsg = fmt.Sprintf(a.tr("存在多个同名 MCP 服务 %q，请先在设置中解决冲突", "Ambiguous MCP server %q"), targetName)
			a.notifyToast(a.tr("MCP 服务名存在歧义", "Ambiguous MCP Server"), a.statusMsg, "warning")
			return true
		}
		if !found {
			if caseHint != "" {
				a.statusMsg = fmt.Sprintf(a.tr("未找到完全匹配的 MCP 服务 %q（区分大小写；是否指 %q？）", "Exact MCP server %q not found (did you mean %q?)"), targetName, caseHint)
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("未找到名为 %q 的 MCP 服务，请先执行 /mcp 刷新列表", "MCP server %q not found; run /mcp to refresh"), targetName)
			}
			a.notifyToast(a.tr("未找到 MCP 服务", "MCP Server Not Found"), a.statusMsg, "warning")
			return true
		}
		if ok, reason := ai.CheckMCPActionCapability(srv, kind, "toggle-disable"); !ok {
			a.statusMsg = reason
			a.notifyToast(a.tr("无法切换 MCP 状态", "Cannot Toggle MCP"), reason, "warning")
			return true
		}
		a.toggleSessionMCPAsync(snap.ID, srv.Name, sub == "enable")
		return true

	case "logout":
		if kind == ai.BackendOpenAICompat {
			_, reason := ai.CheckMCPActionCapability(ai.MCPServerStatus{Name: targetName}, kind, "logout")
			a.statusMsg = reason
			a.notifyToast(a.tr("不支持 MCP 注销", "MCP Logout Unavailable"), reason, "warning")
			return true
		}
		if targetName == "" {
			a.statusMsg = a.tr("请指定要注销的 MCP 服务名，例如 /mcp logout devops", "Specify an MCP server name, e.g. /mcp logout devops")
			a.notifyToast(a.tr("缺少 MCP 服务名", "Missing MCP Server Name"), a.statusMsg, "warning")
			return true
		}
		mcpSnap := a.ai.mgr.MCPSnapshot(snap.ID)
		srv, found, ambiguous, caseHint := findExactMCPServer(mcpSnap.Servers, targetName)
		if ambiguous {
			a.statusMsg = fmt.Sprintf(a.tr("存在多个同名 MCP 服务 %q，请先在设置中解决冲突", "Ambiguous MCP server %q"), targetName)
			a.notifyToast(a.tr("MCP 服务名存在歧义", "Ambiguous MCP Server"), a.statusMsg, "warning")
			return true
		}
		if !found {
			if caseHint != "" {
				a.statusMsg = fmt.Sprintf(a.tr("未找到完全匹配的 MCP 服务 %q（区分大小写；是否指 %q？）", "Exact MCP server %q not found (did you mean %q?)"), targetName, caseHint)
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("未找到名为 %q 的 MCP 服务，请先执行 /mcp 刷新列表", "MCP server %q not found; run /mcp to refresh"), targetName)
			}
			a.notifyToast(a.tr("未找到 MCP 服务", "MCP Server Not Found"), a.statusMsg, "warning")
			return true
		}
		if ok, reason := ai.CheckMCPActionCapability(srv, kind, "logout"); !ok {
			a.statusMsg = reason
			a.notifyToast(a.tr("无法注销 MCP 凭据", "Cannot Logout MCP"), reason, "warning")
			return true
		}
		a.logoutSessionMCPAsync(snap.ID, srv.Name)
		return true

	default:
		validSubs := "status / auth / reconnect / disable / enable / logout / settings"
		switch {
		case kind == ai.BackendOpenAICompat:
			validSubs = "status / settings"
		case kind == ai.BackendACP && isCodexACP:
			validSubs = "status / auth / reconnect / logout / settings"
		case kind == ai.BackendACP:
			validSubs = "status / settings"
		}
		a.statusMsg = fmt.Sprintf(
			a.tr("未知 /mcp 子命令 %q（当前后端可用：%s）", "Unknown /mcp subcommand %q (valid for current backend: %s)"),
			sub,
			validSubs,
		)
		a.notifyToast(a.tr("未知 /mcp 子命令", "Unknown /mcp Subcommand"), a.statusMsg, "warning")
		return true
	}
}

func mcpSnapshotHasActiveOp(snap ai.MCPSessionSnapshot, opSeq uint64) bool {
	if opSeq == 0 {
		return false
	}
	for _, srv := range snap.Servers {
		if srv.AuthOp != nil && srv.AuthOp.OpSeq == opSeq {
			return true
		}
	}
	return false
}

func mcpServerStatusInSnapshot(snap ai.MCPSessionSnapshot, serverName string) (ai.MCPServerStatus, bool) {
	for _, srv := range snap.Servers {
		if srv.Name == serverName && !srv.Builtin {
			return srv, true
		}
	}
	for _, srv := range snap.Servers {
		if srv.Name == serverName {
			return srv, true
		}
	}
	return ai.MCPServerStatus{}, false
}

// startMCPAuthFlow starts the two-step async OAuth flow (either in an isolated
// built-in terminal bound to binding.OpSeq or via a background CLI goroutine).
// BeginMCPAuth resolves CLI binary paths off the UI thread to keep painting smooth.
func (a *App) startMCPAuthFlow(sessionID, serverName string, viaTerminal bool) {
	if a == nil || a.ai.mgr == nil || a.winClosed.Load() {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	serverName = strings.TrimSpace(serverName)
	if sessionID == "" || serverName == "" {
		return
	}
	startKey := sessionID + "::" + serverName
	if a.ai.mcp.pendingAuthStart == nil {
		a.ai.mcp.pendingAuthStart = make(map[string]bool)
	}
	if a.ai.mcp.pendingAuthStart[startKey] {
		return
	}
	a.ai.mcp.pendingAuthStart[startKey] = true
	a.statusMsg = fmt.Sprintf(a.tr("正在为 %s 发起 MCP 授权…", "Starting MCP login for %s…"), serverName)

	origMgr := a.ai.mgr
	origGen := a.ai.mcp.workspaceGen
	go func() {
		binding, argv, workDir, err := origMgr.BeginMCPAuth(sessionID, serverName, viaTerminal)
		if a.winClosed.Load() {
			if err == nil {
				origMgr.CancelMCPAuth(binding)
			}
			return
		}
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				if err == nil {
					origMgr.CancelMCPAuth(binding)
				}
				return
			}
			delete(a.ai.mcp.pendingAuthStart, startKey)
			if err != nil {
				a.statusMsg = err.Error()
				a.notifyToast(a.tr("无法启动 MCP 授权", "MCP Login Failed"), err.Error(), "warning")
				return
			}
			a.launchMCPAuthAfterBegin(origMgr, origGen, binding, serverName, argv, workDir, viaTerminal)
		})
	}()
}

func (a *App) launchMCPAuthAfterBegin(
	origMgr *ai.Manager,
	origGen uint64,
	binding ai.MCPOpBinding,
	serverName string,
	argv []string,
	workDir string,
	viaTerminal bool,
) {
	if !a.mcpAsyncContextValid(origMgr, origGen) {
		origMgr.CancelMCPAuth(binding)
		return
	}
	// If the binding was already cancelled or invalidated while BeginMCPAuth's
	// postUI callback was in transit, do not spawn a terminal or CLI subprocess.
	if !mcpSnapshotHasActiveOp(origMgr.MCPSnapshot(binding.SessionID), binding.OpSeq) {
		return
	}

	if viaTerminal {
		title := fmt.Sprintf("MCP 登录 · %s", serverName)
		spawnDone := false
		var deferredExit *int
		var termSess *termSession
		termSess = a.spawnMCPAuthTerminal(title, workDir, argv, nil, binding.OpSeq, func(exitCode int) {
			if !spawnDone {
				code := exitCode
				deferredExit = &code
				return
			}
			// Invoked on UI thread by panels.go after terminal exit.
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				origMgr.CancelMCPAuth(binding)
				return
			}
			if termSess != nil && strings.TrimSpace(termSess.err) != "" {
				return
			}
			a.finishMCPAuthAsync(origMgr, origGen, binding, serverName, exitCode, nil)
		})
		spawnDone = true
		if termSess == nil {
			origMgr.CancelMCPAuth(binding)
			a.statusMsg = a.tr("无法打开内置终端执行 MCP 授权", "Unable to open terminal for MCP login")
			a.notifyToast(a.tr("终端启动失败", "Terminal Launch Failed"), a.statusMsg, "error")
			return
		}
		if spawnErrStr := strings.TrimSpace(termSess.err); spawnErrStr != "" {
			origMgr.CancelMCPAuth(binding)
			a.statusMsg = spawnErrStr
			a.notifyToast(a.tr("终端启动失败", "Terminal Launch Failed"), spawnErrStr, "error")
			return
		}
		if deferredExit != nil {
			a.finishMCPAuthAsync(origMgr, origGen, binding, serverName, *deferredExit, nil)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), mcpBackgroundAuthTimeout)
	if a.ai.mcp.activeAuthCancel == nil {
		a.ai.mcp.activeAuthCancel = make(map[uint64]context.CancelFunc)
	}
	a.ai.mcp.activeAuthCancel[binding.OpSeq] = cancel

	go func() {
		defer cancel()
		exitCode, _, cliErr := ai.RunMCPLoginCLI(ctx, argv, workDir, nil)
		completeCtx, completeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer completeCancel()
		snap, note, completeErr := origMgr.CompleteMCPAuth(completeCtx, binding, exitCode, cliErr)
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				return
			}
			if a.ai.mcp.activeAuthCancel != nil {
				delete(a.ai.mcp.activeAuthCancel, binding.OpSeq)
			}
			a.reportMCPAuthResult(serverName, snap, note, completeErr)
		})
	}()
}

func (a *App) finishMCPAuthAsync(origMgr *ai.Manager, origGen uint64, binding ai.MCPOpBinding, serverName string, exitCode int, cliErr error) {
	if !a.mcpAsyncContextValid(origMgr, origGen) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		snap, note, completeErr := origMgr.CompleteMCPAuth(ctx, binding, exitCode, cliErr)
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				return
			}
			a.reportMCPAuthResult(serverName, snap, note, completeErr)
		})
	}()
}

func (a *App) cancelMCPAuthFlow(sessionID string, binding ai.MCPOpBinding) {
	if a.ai.mgr != nil {
		a.ai.mgr.CancelMCPAuth(binding)
	}
	if a.ai.mcp.activeAuthCancel != nil {
		if cancel, ok := a.ai.mcp.activeAuthCancel[binding.OpSeq]; ok && cancel != nil {
			cancel()
			delete(a.ai.mcp.activeAuthCancel, binding.OpSeq)
		}
	}
	if binding.ViaTerminal {
		a.cancelMCPAuthTerminal(binding.OpSeq)
	}
	a.statusMsg = a.tr("已取消 MCP 授权流程", "Cancelled MCP login")
}

func (a *App) reportMCPAuthResult(serverName string, snap ai.MCPSessionSnapshot, note string, err error) {
	if errors.Is(err, ai.ErrStaleMCPOpBinding) || errors.Is(err, context.Canceled) {
		// Stale/cancelled operation callbacks are silently discarded without mutating UI state.
		return
	}
	if err != nil {
		msg := strings.TrimSpace(note)
		if msg == "" {
			msg = err.Error()
		}
		a.statusMsg = msg
		a.notifyToast(fmt.Sprintf(a.tr("MCP 授权失败 · %s", "MCP Auth Failed · %s"), serverName), msg, "warning")
		return
	}
	msg := strings.TrimSpace(note)
	srv, found := mcpServerStatusInSnapshot(snap, serverName)
	switch {
	case found && srv.Status == ai.MCPStatusConnected:
		if msg == "" {
			msg = fmt.Sprintf(a.tr("已完成 %s 的 MCP 授权并确认连接", "Completed MCP auth and verified connection for %s"), serverName)
		}
		a.statusMsg = msg
		a.notifyToast(fmt.Sprintf(a.tr("MCP 授权完成 · %s", "MCP Auth Complete · %s"), serverName), msg, "success")
	case found && (srv.Status == ai.MCPStatusAuthorizedPendingReload || srv.Status == ai.MCPStatusNeedsReload):
		if msg == "" {
			msg = fmt.Sprintf(a.tr("已完成 %s 的 MCP 授权（待会话重载后生效）", "Completed MCP auth for %s (pending session reload)"), serverName)
		}
		a.statusMsg = msg
		a.notifyToast(fmt.Sprintf(a.tr("MCP 已授权待重载 · %s", "MCP Auth Pending Reload · %s"), serverName), msg, "info")
	default:
		if msg == "" {
			msg = fmt.Sprintf(a.tr("CLI 授权流程已结束，但当前会话尚未确认 %s 恢复连接", "Auth CLI finished, but %s connection is not yet verified"), serverName)
		}
		a.statusMsg = msg
		a.notifyToast(fmt.Sprintf(a.tr("MCP 授权未确认连接 · %s", "MCP Auth Unverified · %s"), serverName), msg, "warning")
	}
}

func (a *App) refreshSessionMCPAsync(sessionID string) {
	if a.ai.mgr == nil || strings.TrimSpace(sessionID) == "" || a.winClosed.Load() {
		return
	}
	if a.ai.mcp.refreshingSession == sessionID {
		return
	}
	a.ai.mcp.refreshingSession = sessionID
	origMgr := a.ai.mgr
	origGen := a.ai.mcp.workspaceGen
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), mcpRefreshTimeout)
		defer cancel()
		_, err := origMgr.RefreshMCPStatus(ctx, sessionID)
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				return
			}
			if a.ai.mcp.refreshingSession == sessionID {
				a.ai.mcp.refreshingSession = ""
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				a.statusMsg = err.Error()
			}
		})
	}()
}

func (a *App) reconnectSessionMCPAsync(sessionID, serverName string) {
	if a.ai.mgr == nil || strings.TrimSpace(sessionID) == "" || a.winClosed.Load() {
		return
	}
	opSuffix := serverName
	if opSuffix == "" {
		opSuffix = "*"
	}
	opKey := sessionID + "::" + opSuffix
	if a.ai.mcp.busyOps == nil {
		a.ai.mcp.busyOps = make(map[string]string)
	}
	if a.ai.mcp.busyOps[opKey] != "" {
		return
	}
	a.ai.mcp.busyOps[opKey] = a.tr("重连中…", "Reconnecting…")
	origMgr := a.ai.mgr
	origGen := a.ai.mcp.workspaceGen
	var backendKind ai.BackendKind
	if sessSnap, _, _, ok := origMgr.SnapshotSession(sessionID); ok {
		backendKind, _, _ = a.mcpBackendInfo(sessSnap)
	}
	opTimeout := mcpReloadTimeoutForBackend(backendKind, serverName)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
		defer cancel()
		snap, note, err := origMgr.ReconnectMCP(ctx, sessionID, serverName)
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				return
			}
			delete(a.ai.mcp.busyOps, opKey)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := strings.TrimSpace(note)
				if msg == "" {
					msg = err.Error()
				}
				a.statusMsg = msg
				a.notifyToast(a.tr("MCP 重连失败", "MCP Reconnect Failed"), msg, "warning")
				return
			}
			msg := strings.TrimSpace(note)
			if serverName == "" {
				// Codex bare /mcp reconnect does not return structured live connection verification.
				if msg == "" {
					msg = a.tr("已向 Codex 发送 /mcp reconnect（运行态需后续工具调用确认）", "Sent /mcp reconnect to Codex (live status pending verification)")
				}
				a.statusMsg = msg
				a.notifyToast(a.tr("已发送 MCP 重载", "MCP Reload Sent"), msg, "info")
				return
			}
			srv, found := mcpServerStatusInSnapshot(snap, serverName)
			if found && srv.Status == ai.MCPStatusConnected {
				if msg == "" {
					msg = fmt.Sprintf(a.tr("已重连 MCP 服务 %s", "Reconnected MCP server %s"), serverName)
				}
				a.statusMsg = msg
				a.notifyToast(a.tr("MCP 重连完成", "MCP Reconnected"), msg, "success")
				return
			}
			if msg == "" {
				msg = fmt.Sprintf(a.tr("已发送重连请求，但未能确认 %s 恢复连接", "Reconnect sent, but %s is not verified connected"), serverName)
			}
			a.statusMsg = msg
			a.notifyToast(a.tr("MCP 重连未确认恢复", "MCP Reconnect Unverified"), msg, "warning")
		})
	}()
}

func (a *App) toggleSessionMCPAsync(sessionID, serverName string, enabled bool) {
	if a.ai.mgr == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(serverName) == "" || a.winClosed.Load() {
		return
	}
	opKey := sessionID + "::" + serverName
	if a.ai.mcp.busyOps == nil {
		a.ai.mcp.busyOps = make(map[string]string)
	}
	if a.ai.mcp.busyOps[opKey] != "" {
		return
	}
	if enabled {
		a.ai.mcp.busyOps[opKey] = a.tr("启用中…", "Enabling…")
	} else {
		a.ai.mcp.busyOps[opKey] = a.tr("停用中…", "Disabling…")
	}
	origMgr := a.ai.mgr
	origGen := a.ai.mcp.workspaceGen
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), mcpControlOpTimeout)
		defer cancel()
		_, err := origMgr.ToggleMCP(ctx, sessionID, serverName, enabled)
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				return
			}
			delete(a.ai.mcp.busyOps, opKey)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.statusMsg = err.Error()
				a.notifyToast(a.tr("切换 MCP 失败", "MCP Toggle Failed"), err.Error(), "warning")
				return
			}
			var msg string
			if enabled {
				msg = fmt.Sprintf(a.tr("已在此项目启用 MCP 服务 %s", "Enabled MCP server %s in project"), serverName)
			} else {
				msg = fmt.Sprintf(a.tr("已在此项目停用 MCP 服务 %s", "Disabled MCP server %s in project"), serverName)
			}
			a.statusMsg = msg
			a.notifyToast(a.tr("已更新项目 MCP 状态", "Project MCP Updated"), msg, "info")
		})
	}()
}

func (a *App) logoutSessionMCPAsync(sessionID, serverName string) {
	if a.ai.mgr == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(serverName) == "" || a.winClosed.Load() {
		return
	}
	snap, _, _, ok := a.ai.mgr.SnapshotSession(sessionID)
	if !ok {
		return
	}
	kind, isCodexACP, backend := a.mcpBackendInfo(snap)
	var (
		cliKind       string
		claudeBackend *ai.ClaudeCLIBackend
	)
	switch {
	case kind == ai.BackendClaudeCLI:
		cliKind = "claude"
		if cb, ok := backend.(*ai.ClaudeCLIBackend); ok && cb != nil {
			claudeBackend = cb
		}
	case kind == ai.BackendACP && isCodexACP:
		cliKind = "codex"
	default:
		reason := a.tr("当前后端不支持外部 MCP 注销", "Current backend does not support MCP logout")
		a.statusMsg = reason
		a.notifyToast(a.tr("无法注销 MCP", "MCP Logout Unavailable"), reason, "warning")
		return
	}

	opKey := sessionID + "::" + serverName
	if a.ai.mcp.busyOps == nil {
		a.ai.mcp.busyOps = make(map[string]string)
	}
	if a.ai.mcp.busyOps[opKey] != "" {
		return
	}
	a.ai.mcp.busyOps[opKey] = a.tr("注销中…", "Logging out…")
	origMgr := a.ai.mgr
	origGen := a.ai.mcp.workspaceGen
	workDir := snap.WorkspaceRoot
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), mcpControlOpTimeout)
		defer cancel()
		var bin string
		if claudeBackend != nil {
			bin = claudeBackend.ResolvedBinaryPath()
		}
		err := ai.RunMCPLogoutCLI(ctx, bin, cliKind, serverName, workDir, nil)
		if err == nil {
			_, _ = origMgr.RefreshMCPStatus(ctx, sessionID)
		}
		a.postUI(func() {
			if !a.mcpAsyncContextValid(origMgr, origGen) {
				return
			}
			delete(a.ai.mcp.busyOps, opKey)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.statusMsg = err.Error()
				a.notifyToast(a.tr("MCP 注销失败", "MCP Logout Failed"), err.Error(), "warning")
				return
			}
			msg := fmt.Sprintf(a.tr("已注销 MCP 服务 %s 的 OAuth 凭据", "Logged out OAuth credentials for %s"), serverName)
			a.statusMsg = msg
			a.notifyToast(a.tr("MCP 已注销", "MCP Logged Out"), msg, "info")
		})
	}()
}
