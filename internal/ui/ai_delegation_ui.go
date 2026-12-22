package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/theme"
)

var delegationSlugRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func (a *App) delegationHub() *ai.Hub {
	if a != nil && a.ai.delegationHub != nil {
		return a.ai.delegationHub
	}
	return ai.GlobalHub()
}

func (a *App) setParentManuallyStopped(sessionID string, stopped bool) {
	if a == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	a.syncMu.Lock()
	if stopped {
		if a.ai.delegateManuallyStopped == nil {
			a.ai.delegateManuallyStopped = make(map[string]bool)
		}
		a.ai.delegateManuallyStopped[sessionID] = true
	} else if a.ai.delegateManuallyStopped != nil {
		delete(a.ai.delegateManuallyStopped, sessionID)
	}
	a.syncMu.Unlock()
}

func (a *App) isParentManuallyStopped(sessionID string) bool {
	if a == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return a.ai.delegateManuallyStopped != nil && a.ai.delegateManuallyStopped[sessionID]
}

func (a *App) bumpParentStopEpoch(sessionID string) uint64 {
	if a == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	a.syncMu.Lock()
	if a.ai.delegateStopEpochs == nil {
		a.ai.delegateStopEpochs = make(map[string]uint64)
	}
	a.ai.delegateStopEpochs[sessionID]++
	next := a.ai.delegateStopEpochs[sessionID]
	a.syncMu.Unlock()
	return next
}

func (a *App) parentStopEpoch(sessionID string) uint64 {
	if a == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.ai.delegateStopEpochs == nil {
		return 0
	}
	return a.ai.delegateStopEpochs[sessionID]
}

func (a *App) registerDelegateCancel(key, childSessionID string, cancel context.CancelFunc) {
	if a == nil || strings.TrimSpace(key) == "" || cancel == nil {
		return
	}
	a.syncMu.Lock()
	if a.ai.delegateCancels == nil {
		a.ai.delegateCancels = make(map[string]delegateCancelEntry)
	}
	prev := a.ai.delegateCancels[key].cancel
	a.ai.delegateCancels[key] = delegateCancelEntry{
		sessionID: strings.TrimSpace(childSessionID),
		cancel:    cancel,
	}
	a.syncMu.Unlock()
	if prev != nil {
		prev()
	}
}

func (a *App) clearDelegateCancel(key string) {
	if a == nil || strings.TrimSpace(key) == "" {
		return
	}
	a.syncMu.Lock()
	if a.ai.delegateCancels != nil {
		delete(a.ai.delegateCancels, key)
	}
	a.syncMu.Unlock()
}

func (a *App) cancelDelegationsForSession(sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if a == nil || sid == "" {
		return
	}
	var toCancel []context.CancelFunc
	a.syncMu.Lock()
	for k, entry := range a.ai.delegateCancels {
		if entry.sessionID == sid {
			if entry.cancel != nil {
				toCancel = append(toCancel, entry.cancel)
			}
			delete(a.ai.delegateCancels, k)
		}
	}
	a.syncMu.Unlock()
	for _, fn := range toCancel {
		fn()
	}
}

func (a *App) cancelAllDelegations() {
	if a == nil {
		return
	}
	a.syncMu.Lock()
	entries := a.ai.delegateCancels
	a.ai.delegateCancels = nil
	a.syncMu.Unlock()
	for _, entry := range entries {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
}

func (a *App) currentTargetIDForSession(sessID string) string {
	if a == nil {
		return ""
	}
	return a.currentTargetIDForSessionWithMgr(a.ai.mgrAtomic.Load(), sessID)
}

func (a *App) currentTargetIDForSessionWithMgr(mgr *ai.Manager, sessID string) string {
	if a == nil {
		return ""
	}
	return a.currentTargetIDForSessionWithMgrHub(mgr, a.delegationHub(), sessID)
}

func (a *App) currentTargetIDForSessionWithMgrHub(mgr *ai.Manager, hub *ai.Hub, sessID string) string {
	sid := strings.TrimSpace(sessID)
	if a == nil || sid == "" {
		return ""
	}
	if hub == nil {
		hub = a.delegationHub()
	}
	if mgr != nil {
		if snap, _, _, ok := mgr.SnapshotSession(sid); ok {
			if tid := strings.TrimSpace(snap.TargetID); tid != "" {
				if t := hub.Target(tid); t != nil {
					if t.CleanupState != ai.CleanupCleaned {
						return t.TargetID
					}
					return ""
				}
				return tid
			}
		}
	}
	var best *ai.TargetSpec
	for _, t := range hub.Targets() {
		if t == nil || t.SessionID != sid || t.CleanupState == ai.CleanupCleaned {
			continue
		}
		if best == nil {
			best = t
			continue
		}
		if t.ExecState.IsActive() && !best.ExecState.IsActive() {
			best = t
			continue
		}
		if best.ExecState.IsActive() && !t.ExecState.IsActive() {
			continue
		}
		if t.UpdatedAt.After(best.UpdatedAt) || (t.UpdatedAt.Equal(best.UpdatedAt) && t.Version > best.Version) {
			best = t
		}
	}
	if best != nil {
		return best.TargetID
	}
	return ""
}

func (a *App) currentTargetRunIDForSessionWithMgrHub(mgr *ai.Manager, hub *ai.Hub, sessID string) string {
	sid := strings.TrimSpace(sessID)
	if a == nil || sid == "" {
		return ""
	}
	if hub == nil {
		hub = a.delegationHub()
	}
	if hub == nil {
		return ""
	}
	tid := a.currentTargetIDForSessionWithMgrHub(mgr, hub, sid)
	if tid == "" {
		return ""
	}
	if spec := hub.Target(tid); spec != nil {
		return strings.TrimSpace(spec.RunID)
	}
	return ""
}

// sessionBoundRepoCanon resolves the canonical repository root bound to sessID
// in strict priority order: BoundRepoRoot > linked TargetSpec.RepoCanonicalID >
// BoundWorkdir > WorkspaceRoot > activeEngine().RootDir(). Safe to call from
// any background goroutine (never reads unsynchronized a.ai.mgr or a.eng).
func (a *App) sessionBoundRepoCanon(mgr *ai.Manager, hub *ai.Hub, sessID string) string {
	if a == nil {
		return ""
	}
	sid := strings.TrimSpace(sessID)
	if hub == nil {
		hub = a.delegationHub()
	}
	if mgr != nil && sid != "" {
		if snap, _, _, ok := mgr.SnapshotSession(sid); ok {
			if v := canonicalRawWorkspaceKey(snap.BoundRepoRoot); v != "" {
				return v
			}
			if tid := strings.TrimSpace(snap.TargetID); tid != "" && hub != nil {
				if spec := hub.Target(tid); spec != nil {
					if v := canonicalRawWorkspaceKey(spec.RepoCanonicalID); v != "" {
						return v
					}
				}
			}
			if v := canonicalRawWorkspaceKey(snap.BoundWorkdir); v != "" {
				return v
			}
			if v := canonicalRawWorkspaceKey(snap.WorkspaceRoot); v != "" {
				return v
			}
		}
	}
	if hub != nil && sid != "" {
		if tid := a.currentTargetIDForSessionWithMgrHub(mgr, hub, sid); tid != "" {
			if spec := hub.Target(tid); spec != nil {
				if v := canonicalRawWorkspaceKey(spec.RepoCanonicalID); v != "" {
					return v
				}
			}
		}
	}
	if curEng := a.activeEngine(); curEng != nil {
		return canonicalRawWorkspaceKey(curEng.RootDir())
	}
	return ""
}

// aiDelegateModalOpen reports whether the parallel-agent dispatch modal is open.
func (a *App) aiDelegateModalOpen() bool {
	return a != nil && a.ai.delegateModalOpen
}

// openAIDelegateModal opens the calm "Delegate to Parallel Agent" modal,
// optionally pre-selecting an existing child session to reuse for follow-up.
func (a *App) openAIDelegateModal(reuseChildID string) {
	if a == nil {
		return
	}
	a.ensureActiveAISession()
	a.ai.popover = ""
	a.ai.delegateModalOpen = true
	a.ai.delegateErr = ""
	a.ai.delegateTaskInput = ""
	a.ai.delegateReuseChildID = strings.TrimSpace(reuseChildID)

	defaultRepo := a.sessionBoundRepoCanon(a.ai.mgr, a.delegationHub(), a.ai.activeID)
	if defaultRepo == "" && a.eng != nil {
		defaultRepo = a.eng.RootDir()
	}
	a.ai.delegateRepo = defaultRepo
	a.ai.delegateMode = "readonly"
	a.ai.delegateProvider = a.defaultDelegationProvider()
	a.ai.delegateBatchMode = false
	a.ai.delegateBatchProviders = map[string]bool{
		a.ai.delegateProvider: true,
	}
	a.ai.delegateAutoWake = true

	if a.ai.delegateReuseChildID != "" {
		a.ai.delegateBatchMode = false
		a.ai.delegateBatchProviders = nil
		if prior := a.latestDelegationForChild(a.ai.delegateReuseChildID); prior != nil {
			if strings.TrimSpace(prior.Provider) != "" {
				a.ai.delegateProvider = normalizeDelegationProvider(prior.Provider)
			}
			if strings.TrimSpace(prior.RepoCanonicalID) != "" {
				a.ai.delegateRepo = prior.RepoCanonicalID
			}
			if prior.Location == ai.LocationWorktree || prior.Permission != ai.PermReadOnly {
				a.ai.delegateMode = "worktree"
				a.ai.delegateAutoWake = false
			}
		}
	}
	if a.ai.delegateMode == "worktree" || (defaultRepo != "" && a.ai.delegateRepo != "" && !sameWorkspaceDir(a.ai.delegateRepo, defaultRepo)) {
		a.ai.delegateAutoWake = false
	}
}

func (a *App) selectedDelegationBatchProviders() []string {
	if a == nil || len(a.ai.delegateBatchProviders) == 0 {
		return nil
	}
	var out []string
	for _, prov := range []string{"Codex", "Claude", "OpenAI"} {
		if a.ai.delegateBatchProviders[prov] {
			out = append(out, prov)
		}
	}
	return out
}

func (a *App) defaultDelegationProvider() string {
	if cur := a.currentAISessionSnapshot(); cur != nil {
		return normalizeDelegationProvider(cur.BackendID)
	}
	bID, _, _ := a.defaultAIBackendAndModel()
	return normalizeDelegationProvider(bID)
}

func normalizeDelegationProvider(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(s, "codex"):
		return "Codex"
	case strings.Contains(s, "claude"):
		return "Claude"
	case strings.Contains(s, "openai"), strings.Contains(s, "gpt"), strings.Contains(s, "ollama"):
		return "OpenAI"
	default:
		return "Claude"
	}
}

func delegationProviderDisplay(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "Agent"
	}
	l := strings.ToLower(s)
	switch {
	case strings.Contains(l, "codex"):
		return "Codex"
	case strings.Contains(l, "claude"):
		return "Claude"
	case strings.Contains(l, "openai"):
		return "OpenAI"
	default:
		return s
	}
}

func (a *App) latestDelegationForChild(childSessionID string) *ai.DelegationRecord {
	var best *ai.DelegationRecord
	for _, rec := range a.delegationHub().Delegations().AllDelegations() {
		if rec.ChildSessionID != childSessionID {
			continue
		}
		cp := rec
		if best == nil || cp.Attempt > best.Attempt || (cp.Attempt == best.Attempt && cp.CreatedAt.After(best.CreatedAt)) {
			best = &cp
		}
	}
	return best
}

func clipDelegationPreview(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	var kept []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		kept = append(kept, ln)
		if len(kept) >= 2 {
			break
		}
	}
	joined := strings.Join(kept, "\n")
	if runes := []rune(joined); len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes])) + "…"
	}
	return joined
}

// aiReturnToParentBar renders a calm 1-line return bar at the top of aiSidebarView
// whenever the user navigated into a delegated child session.
func (a *App) aiReturnToParentBar(c *ui.Context, p theme.Palette) {
	if a.ai.activeID == "" || a.ai.parentReturnFor == nil {
		return
	}
	parentID := strings.TrimSpace(a.ai.parentReturnFor[a.ai.activeID])
	if parentID == "" {
		return
	}
	parentTitle := ""
	if a.ai.mgr != nil {
		parentTitle = strings.TrimSpace(a.ai.mgr.SessionTitle(parentID))
	}
	ui.Row(c.Key("ai-return-parent-bar")).FillWidth().Height(28).Shrink(0).Padding(0, 10).Gap(8).
		AlignItems(ui.Center).Background(p.GroupBg.Alpha(0.72)).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Unselectable().Children(func() {
		backBtn := ui.Row(c.Key("ai-return-parent-btn")).Height(22).Padding(0, 6).Gap(4).
			AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer).
			Role(ui.RoleButton).Label(a.tr("返回父对话", "Return to parent conversation"))
		if backBtn.Hovered() {
			backBtn.Background(p.Hover)
		}
		backBtn.Children(func() {
			ui.Text(c, a.tr("← 返回父对话", "← Back to parent")).FontSize(11).Bold().TextColor(p.Accent).SingleLine()
		})
		if backBtn.Clicked() {
			a.selectAIConversation(parentID)
		}
		if parentTitle != "" {
			ui.Text(c, parentTitle).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		} else {
			ui.Box(c).Grow(1)
		}
		ui.Text(c, a.tr("子代理对话", "Child session")).FontSize(10).TextColor(p.TextDim).SingleLine().Shrink(0)
	})
}

// aiDelegationStripView renders Plan A calm 1-line collapsible delegation rows
// inside the conversation stream for delegations initiated by sessID.
func (a *App) aiDelegationStripView(c *ui.Context, p theme.Palette, sessID string) {
	if strings.TrimSpace(sessID) == "" {
		return
	}
	records := a.delegationHub().Delegations().DelegationsForParent(sessID)
	if len(records) == 0 {
		return
	}
	// Detect any active delegation groups with >=1 completed undelivered member
	// while other siblings are still running so we can offer a quiet "提前汇总" action.
	type partialGroupInfo struct {
		groupID   string
		title     string
		doneCount int
		total     int
	}
	var partialGroups []partialGroupInfo
	groupIndex := make(map[string]int)
	groupRunning := make(map[string]int)
	groupReady := make(map[string]int)
	for _, rec := range records {
		gid := strings.TrimSpace(rec.GroupID)
		if gid == "" {
			continue
		}
		idx, ok := groupIndex[gid]
		if !ok {
			idx = len(partialGroups)
			groupIndex[gid] = idx
			partialGroups = append(partialGroups, partialGroupInfo{
				groupID: gid,
				title:   strings.TrimSpace(rec.GroupTitle),
				total:   rec.GroupSize,
			})
		}
		if rec.GroupSize > partialGroups[idx].total {
			partialGroups[idx].total = rec.GroupSize
		}
		if !rec.ExecState.IsTerminal() {
			groupRunning[gid]++
		} else {
			partialGroups[idx].doneCount++
			if rec.DeliveryState == ai.DeliveryAwaitingGroup {
				groupReady[gid]++
			}
		}
	}
	ui.Column(c.Key("ai-delegation-strip-" + sessID)).FillWidth().Gap(5).Unselectable().Children(func() {
		for _, grp := range partialGroups {
			g := grp
			if groupReady[g.groupID] == 0 || groupRunning[g.groupID] == 0 {
				continue
			}
			total := g.total
			if total < g.doneCount+groupRunning[g.groupID] {
				total = g.doneCount + groupRunning[g.groupID]
			}
			lbl := g.title
			if lbl == "" {
				lbl = a.tr("并行任务组", "Parallel group")
			}
			ui.Row(c.Key("ai-dlg-group-"+g.groupID)).FillWidth().Height(26).Padding(0, 8).Gap(6).
				AlignItems(ui.Center).Radius(5).Background(p.Accent.Alpha(0.06)).
				BorderWidth(1).BorderColor(p.Accent.Alpha(0.22)).Children(func() {
				ui.Textf(c, "%s · %d/%d %s", lbl, g.doneCount, total, a.tr("已完成", "done")).
					FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if delegationQuietAction(c, p, "ai-dlg-join-"+g.groupID, a.tr("提前汇总", "Join Now")) {
					a.joinDelegationGroupNow(sessID, g.groupID)
				}
			})
		}
		for _, rec := range records {
			d := rec
			expanded := a.ai.delegateExpanded != nil && a.ai.delegateExpanded[d.DelegationID]
			prov := delegationProviderDisplay(d.Provider)
			title := strings.TrimSpace(d.Title)
			if title == "" {
				title = clipDelegationPreview(d.Prompt, 42)
			}
			if title == "" {
				title = a.tr("并行任务", "Parallel task")
			}

			statusText, statusCol := a.delegationRowStatus(p, d)
			chev := "▸"
			if expanded {
				chev = "▾"
			}
			rowLabel := fmt.Sprintf("↗ %s · %s", prov, title)

			ui.Column(c.Key("ai-dlg-card-" + d.DelegationID)).FillWidth().Radius(6).
				Background(p.GroupBg.Alpha(0.45)).BorderWidth(1).BorderColor(p.Border.Alpha(0.75)).Children(func() {
				hdr := ui.Row(c.Key("ai-dlg-hdr-"+d.DelegationID)).FillWidth().Height(28).Padding(0, 8).Gap(6).
					AlignItems(ui.Center).Cursor(ui.CursorPointer).
					Role(ui.RoleButton).Label(rowLabel).Expanded(expanded)
				if hdr.Hovered() {
					hdr.Background(p.Hover.Alpha(0.65)).Radius(6)
				}
				hdr.Children(func() {
					ui.Text(c, chev).FontSize(10).TextColor(p.TextDim).SingleLine().Shrink(0)
					ui.Text(c, rowLabel).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(title)
					ui.Text(c, statusText).FontSize(10.5).TextColor(statusCol).SingleLine().Shrink(0)
				})
				if hdr.Clicked() {
					if a.ai.delegateExpanded == nil {
						a.ai.delegateExpanded = make(map[string]bool)
					}
					a.ai.delegateExpanded[d.DelegationID] = !expanded
					a.pauseAIStreamAutoScroll()
				}

				if !expanded {
					return
				}
				ui.Column(c.Key("ai-dlg-body-"+d.DelegationID)).FillWidth().Padding(6, 10, 8, 22).Gap(7).
					BorderWidth(1, 0, 0, 0).BorderColor(p.Border.Alpha(0.55)).Children(func() {
					summary := strings.TrimSpace(d.Summary)
					if summary == "" {
						if !d.ExecState.IsTerminal() {
							summary = a.tr("正在后台执行并行任务…", "Running delegated task in the background…")
						} else {
							summary = a.tr("暂无摘要输出。", "No summary output.")
						}
					}
					ui.Text(c, clipDelegationPreview(summary, 180)).FontSize(11).LineHeight(1.45).TextColor(p.TextMuted).FillWidth().Wrap()

					ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
						if delegationQuietAction(c, p, "ai-dlg-inspect-"+d.DelegationID, a.tr("在中心查看", "Inspect in Center")) {
							if a.ai.onInspectDelegation != nil {
								a.ai.onInspectDelegation(d.DelegationID)
							} else {
								a.statusMsg = fmt.Sprintf(a.tr("正在查看并行代理：%s", "Inspecting delegation: %s"), title)
							}
						}
						if delegationQuietAction(c, p, "ai-dlg-enter-"+d.DelegationID, a.tr("进入子对话", "Open Child Chat")) {
							a.enterDelegatedChildSession(sessID, d)
						}
						if delegationQuietAction(c, p, "ai-dlg-followup-"+d.DelegationID, a.tr("再次追问", "Follow Up")) {
							a.openAIDelegateModal(d.ChildSessionID)
						}
					})
				})
			})
		}
	})
}

func delegationQuietAction(c *ui.Context, p theme.Palette, key, label string) bool {
	btn := ui.Row(c.Key(key)).Height(22).Padding(0, 7).Center().Radius(4).
		Background(p.CardBg.Alpha(0.8)).BorderWidth(1).BorderColor(p.Border.Alpha(0.85)).
		Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label)
	if btn.Hovered() {
		btn.Background(p.Hover).BorderColor(p.Accent.Alpha(0.45))
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
	})
	return btn.Clicked()
}

func (a *App) delegationRowStatus(p theme.Palette, d ai.DelegationRecord) (string, ui.Color) {
	if !d.ExecState.IsTerminal() {
		return a.tr("● 运行中", "● Running"), p.AIViolet
	}
	switch d.ExecState {
	case ai.ExecFailed:
		return a.tr("✕ 失败", "✕ Failed"), p.Error
	case ai.ExecCanceled:
		return a.tr("已取消", "Canceled"), p.TextDim
	case ai.ExecInterrupted:
		return a.tr("已中断", "Interrupted"), p.Warning
	}
	switch d.DeliveryState {
	case ai.DeliveryPendingConfirm, ai.DeliveryContextChanged, ai.DeliveryQueued:
		return a.tr("待确认回传", "Pending review"), p.Warning
	case ai.DeliveryAwaitingGroup:
		return a.tr("等待同组", "Waiting group"), p.TextMuted
	case ai.DeliveryConsumed:
		return a.tr("✓ 已回传", "✓ Returned"), p.Success
	default:
		return a.tr("待确认回传", "Pending review"), p.Warning
	}
}

func (a *App) enterDelegatedChildSession(parentSessionID string, d ai.DelegationRecord) {
	if strings.TrimSpace(d.ChildSessionID) == "" {
		return
	}
	if a.ai.parentReturnFor == nil {
		a.ai.parentReturnFor = make(map[string]string)
	}
	a.ai.parentReturnFor[d.ChildSessionID] = parentSessionID

	if a.ai.mgr != nil {
		wsRoot := d.RepoCanonicalID
		if wsRoot == "" && a.eng != nil {
			wsRoot = a.eng.RootDir()
		}
		if rt := a.ai.mgr.GetRuntime(wsRoot, d.ChildSessionID); rt == nil {
			// Ensure a navigable session record exists even if child hasn't persisted yet.
			bID, bKind, model, ok := a.resolveDelegationBackend(d.Provider)
			if !ok {
				bID, bKind, model = a.defaultAIBackendAndModel()
			}
			mode := ai.ModeAsk
			approval := ai.ApprovalReadOnly
			if d.Permission != ai.PermReadOnly {
				mode = ai.ModeAgent
				approval = ai.ApprovalReview
			}
			s := ai.NewDraftSession(wsRoot, bID, bKind, model, mode, approval)
			s.ID = d.ChildSessionID
			s.TargetID = d.ChildTargetID
			if d.Permission == ai.PermReadOnly {
				s.ForceReadOnly = true
			}
			if d.Location == ai.LocationWorktree {
				s.BoundIsWorktree = true
				s.BoundRepoRoot = d.RepoCanonicalID
				if spec := a.delegationHub().Target(d.ChildTargetID); spec != nil {
					s.BoundWorkdir = spec.Workdir
					s.BoundWorktreeGitDir = spec.WorktreeGitDir
					s.BoundWorktreeInstanceID = spec.WorktreeInstanceID
					s.BoundWorktreeBranch = spec.Branch
					s.BoundWorktreeDetached = spec.WorktreeDetached
					if strings.TrimSpace(spec.RepoCanonicalID) != "" {
						s.BoundRepoRoot = spec.RepoCanonicalID
					}
				}
			}
			if strings.TrimSpace(d.Title) != "" {
				s.Title = d.Title
			}
			a.ai.mgr.PutSession(s)
		}
	}
	a.selectAIConversation(d.ChildSessionID)
}

// aiPendingDeliveriesBar renders a separate manual-confirm strip directly above
// aiComposerView when unconsumed delegated results are waiting for the parent
// session. It is strictly isolated from queuedPrompts and composer input.
func (a *App) aiPendingDeliveriesBar(c *ui.Context, p theme.Palette, sessID string) {
	if strings.TrimSpace(sessID) == "" {
		return
	}
	deliveries := a.delegationHub().Delegations().PendingDeliveriesFor(sessID)
	if len(deliveries) == 0 {
		return
	}
	ui.Column(c.Key("ai-pending-deliveries-"+sessID)).FillWidth().Shrink(0).Padding(7, 10).Gap(5).
		Background(p.Accent.Alpha(0.07)).BorderWidth(1, 0, 0, 0).BorderColor(p.Accent.Alpha(0.28)).Unselectable().Children(func() {
		for _, item := range deliveries {
			dlv := item
			summary := strings.TrimSpace(dlv.Summary)
			if summary == "" {
				summary = a.tr("并行代理已完成并等待回传结果", "Parallel agent finished and awaits confirmation")
			}
			srcPrefix := ""
			if len(dlv.Sources) > 0 {
				srcPrefix = strings.Join(dlv.Sources, " · ") + " · "
			}
			ui.Row(c.Key("ai-dlv-" + dlv.DeliveryID)).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, "↗ "+srcPrefix+clipDelegationPreview(summary, 96)).
						FontSize(11).TextColor(p.Text).FillWidth().SingleLine().Ellipsis("…").Tooltip(summary)
					if dlv.HoldReason == "target_context_changed" {
						ui.Text(c, a.tr("父对话上下文已变化，请确认后再注入", "Parent context changed; confirm before injecting")).
							FontSize(10).TextColor(p.Warning).SingleLine().Ellipsis("…")
					} else if dlv.HoldReason == "parent_run_changed" {
						ui.Text(c, a.tr("父任务已开始新一轮执行，请确认后再注入", "Parent task started a new run; confirm before injecting")).
							FontSize(10).TextColor(p.Warning).SingleLine().Ellipsis("…")
					} else if dlv.HoldReason == "cross_repo" {
						ui.Text(c, a.tr("跨仓库回传结果（与父对话绑定仓库不同），请确认后再注入", "Cross-repo result (differs from parent session repo); confirm before injecting")).
							FontSize(10).TextColor(p.Warning).SingleLine().Ellipsis("…")
					} else if dlv.HoldReason == "group_already_joined" {
						ui.Text(c, a.tr("同组任务已提前汇总，该迟到结果需手动确认后注入", "Group was already joined early; confirm before injecting this late result")).
							FontSize(10).TextColor(p.Warning).SingleLine().Ellipsis("…")
					} else if strings.HasPrefix(dlv.HoldReason, "delivery_unsent") || strings.TrimSpace(dlv.LastError) != "" {
						errMsg := a.tr("上次交付在发送前失败，结果已保留，请修复配置后重试", "Previous delivery failed before send; result preserved for retry")
						if detail := strings.TrimSpace(dlv.LastError); detail != "" {
							errMsg += "：" + detail
						}
						ui.Text(c, errMsg).FontSize(10).TextColor(p.Error).SingleLine().Ellipsis("…").Tooltip(errMsg)
					}
				})
				if wincPillBtn(c, p, "ai-dlv-consume-"+dlv.DeliveryID, a.tr("读取并继续", "Read & Continue"), true) {
					a.consumeAndSendPendingDelivery(sessID, dlv.DeliveryID, false)
				}
			})
		}
	})
}

func (a *App) joinDelegationGroupNow(parentSessID, groupID string) bool {
	if a == nil || strings.TrimSpace(parentSessID) == "" || strings.TrimSpace(groupID) == "" {
		return false
	}
	hub := a.delegationHub()
	mgr := a.ai.mgr
	parentCtx := ai.ParentDeliveryContext{
		RepoCanonicalID:     a.sessionBoundRepoCanon(mgr, hub, parentSessID),
		CurrentTargetID:     a.currentTargetIDForSessionWithMgrHub(mgr, hub, parentSessID),
		CurrentParentRunID:  a.currentTargetRunIDForSessionWithMgrHub(mgr, hub, parentSessID),
		StopEpoch:           a.parentStopEpoch(parentSessID),
		ManuallyStopped:     a.isParentManuallyStopped(parentSessID),
		HasBlockingApproval: mgr != nil && mgr.BlockingCount(parentSessID) > 0,
	}
	dlv, shouldAutoWake, err := hub.Delegations().JoinGroupNow(groupID, parentSessID, parentCtx)
	if err != nil {
		a.notifyToast(a.tr("无法提前汇总", "Could Not Join Group"), err.Error(), "warning")
		return false
	}
	a.ai.sessionsDirty.Store(true)
	if dlv != nil && shouldAutoWake {
		if !allDeliveryTargetsValid(hub, dlv) {
			_ = hub.Delegations().ReleaseDelivery(parentSessID, dlv.DeliveryID, "group_member_target_invalidated")
		} else if mgr != nil && !a.winClosed.Load() &&
			!a.isParentManuallyStopped(parentSessID) &&
			mgr.BlockingCount(parentSessID) == 0 && !mgr.IsRunning(parentSessID) &&
			a.currentTargetIDForSessionWithMgrHub(mgr, hub, parentSessID) == strings.TrimSpace(dlv.ReplyToTargetID) {
			a.consumeAndSendPendingDelivery(parentSessID, dlv.DeliveryID, true)
		}
	}
	return true
}

func (a *App) preflightDeliveryScopeRoot(curEng *engine.Engine, parentSnap ai.Session, spec *ai.TargetSpec, isAutoWake bool) bool {
	if curEng == nil {
		return true
	}
	isIsolated := spec != nil && spec.Location == ai.LocationWorktree
	if !isIsolated {
		effDir := rawWorkspacePath(parentSnap.BoundWorkdir)
		if effDir == "" {
			effDir = rawWorkspacePath(parentSnap.WorkspaceRoot)
		}
		if effDir != "" && !isEmptyWorkspacePath(curEng.RootDir()) && !sameRawWorkspaceDir(effDir, curEng.RootDir()) {
			isIsolated = true
		}
	}
	if isIsolated {
		return true
	}
	effScope := rawWorkspacePath(parentSnap.ScopeRoot)
	roots := curEng.WorkspaceRoots()
	if parentSnap.FollowActiveFile && len(roots) > 1 {
		effScope = ""
	}
	if effScope == "" {
		return true
	}
	trimmedScope := strings.TrimSpace(effScope)
	for _, r := range roots {
		if r.Name == effScope || (trimmedScope != "" && r.Name == trimmedScope) || sameRawWorkspaceDir(effScope, r.Dir) {
			return true
		}
	}
	if !isAutoWake {
		msg := fmt.Sprintf(a.tr("项目 %s 已从工作区移除，请重新选择 AI 范围。", "Project %s was removed. Select a new AI scope."), effScope)
		a.statusMsg = msg
		a.notifyToast(a.tr("AI 范围已失效", "AI scope unavailable"), msg, "warning")
	}
	return false
}

func (a *App) applyDeliveryOutcomeToHub(hub *ai.Hub, att ai.DeliveryAttempt, isAutoWake bool) {
	if a == nil || hub == nil {
		return
	}
	did := strings.TrimSpace(att.DeliveryID)
	tok := strings.TrimSpace(att.ClaimToken)
	if did == "" || tok == "" {
		return
	}
	switch att.Outcome {
	case ai.DeliveryOutcomeGuaranteedUnsent:
		if att.SessionReplaced {
			hub.Delegations().MarkParentSessionDeletedForEpoch(att.SessionID, att.DelEpoch)
			a.ai.sessionsDirty.Store(true)
			return
		}
		errMsg := ""
		if att.Err != nil {
			errMsg = strings.TrimSpace(att.Err.Error())
		}
		restored := hub.Delegations().CompensateUnsentDeliveryForSessionEpoch(att.SessionID, att.DelEpoch, did, tok, errMsg)
		a.ai.sessionsDirty.Store(true)
		if restored && !a.winClosed.Load() {
			msg := a.tr("委派结果在发送前失败，已恢复到待交付列表等待重试", "Delegation delivery failed before send; restored to pending deliveries for retry.")
			if errMsg != "" {
				msg += " (" + errMsg + ")"
			}
			a.postUI(func() {
				a.ai.sessionsDirty.Store(true)
				if !a.winClosed.Load() {
					a.statusMsg = msg
					if !isAutoWake {
						a.notifyToast(a.tr("回传未发送，已保留待重试", "Delivery Unsent — Preserved for Retry"), msg, "warning")
					}
				}
			})
		}
	case ai.DeliveryOutcomeDelivered, ai.DeliveryOutcomeUnknown:
		hub.Delegations().ConfirmDeliveredWithToken(did, tok)
		a.ai.sessionsDirty.Store(true)
	}
}

func (a *App) handleManagerDeliveryOutcome(mgr *ai.Manager, att ai.DeliveryAttempt) {
	if a == nil || mgr == nil {
		return
	}
	hub := a.delegationHub()
	if hub == nil {
		return
	}
	a.applyDeliveryOutcomeToHub(hub, att, true)
}

func (a *App) consumeAndSendPendingDelivery(parentSessID, deliveryID string, isAutoWake bool) bool {
	if a == nil || a.ai.mgr == nil || a.ai.mgr.IsClosed() || a.winClosed.Load() {
		return false
	}
	mgr := a.ai.mgr
	parentSessID = strings.TrimSpace(parentSessID)
	deliveryID = strings.TrimSpace(deliveryID)
	if parentSessID == "" || deliveryID == "" {
		return false
	}

	// 1. Pre-check BEFORE claiming: never mix into queuedPrompts, never inject while running or blocked.
	if mgr.IsRunning(parentSessID) {
		if !isAutoWake {
			msg := a.tr("父对话仍在执行中，结果已保留在待确认条中，待空闲后再读取", "Parent conversation is still running; result stays in the pending bar until idle.")
			a.statusMsg = msg
			a.notifyToast(a.tr("父对话正在执行", "Parent Conversation Busy"), msg, "info")
		}
		return false
	}
	if mgr.BlockingCount(parentSessID) > 0 {
		if !isAutoWake {
			msg := a.tr("父对话存在待处理的审批或追问，结果已保留在待确认条中", "Parent conversation has a pending approval or question; result remains held.")
			a.statusMsg = msg
			a.notifyToast(a.tr("父对话等待确认", "Parent Awaiting Confirmation"), msg, "warning")
		}
		return false
	}
	if isAutoWake && a.isParentManuallyStopped(parentSessID) {
		return false
	}

	curEng := a.activeEngine()
	wsRoot := ""
	if curEng != nil {
		wsRoot = curEng.RootDir()
	}
	var parentSess *ai.Session
	if rt := mgr.GetRuntime(wsRoot, parentSessID); rt != nil && rt.Session != nil {
		parentSess = rt.Session
	} else if rt := mgr.GetRuntime("", parentSessID); rt != nil && rt.Session != nil {
		parentSess = rt.Session
	}
	if parentSess == nil || parentSess.ID != parentSessID {
		return false
	}
	parentSnap, _, _, ok := mgr.SnapshotSession(parentSessID)
	if !ok {
		parentSnap = *parentSess
	}
	if policy, hasPolicy := mgr.LatestEffectivePolicy(parentSessID); hasPolicy && policy.Initialized {
		if policy.Deleted {
			if !isAutoWake {
				msg := a.tr("父对话已被删除，无法注入回传结果", "Parent conversation was deleted; cannot inject delivery.")
				a.statusMsg = msg
				a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), msg, "warning")
			}
			return false
		}
		if policy.PendingRebind {
			if !isAutoWake {
				msg := a.launchIneligibleMessage("rebind_in_progress")
				a.statusMsg = msg
				a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), msg, "warning")
			}
			return false
		}
		if reason := sessionPolicyBindingDriftReason(parentSnap, policy, false); reason != "" {
			if !isAutoWake {
				msg := a.launchIneligibleMessage(reason)
				a.statusMsg = msg
				a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), msg, "warning")
			}
			return false
		}
		if policy.ForceReadOnly {
			parentSnap.ForceReadOnly = true
		}
		if policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan {
			parentSnap.Mode = policy.Mode
		}
		parentSnap.Approval = ai.StricterApprovalPolicy(parentSnap.Approval, policy.Approval)
	}

	hub := a.delegationHub()
	guard := a.evaluateAISessionSendGuard(parentSnap)
	parentRepo := guard.effectiveRepo
	if parentRepo == "" {
		parentRepo = wsRoot
	}
	parentOwnershipLost := (guard.targetSpec != nil && !a.canLaunchManagedTarget(hub, guard.targetSpec)) ||
		(parentRepo != "" && hub.EffectiveReviewAccess(hubAccessRootKey(parentRepo), a.windowID()) != ai.AccessManage) ||
		(guard.effectiveDir != "" && !sameRawWorkspaceDir(guard.effectiveDir, parentRepo) && hub.EffectiveReviewAccess(hubAccessRootKey(guard.effectiveDir), a.windowID()) != ai.AccessManage)
	if parentOwnershipLost {
		if !isAutoWake {
			msg := a.tr("当前仓库已由其他窗口接管，只读预览不可注入回传结果，请前往所属窗口操作", "This repository is managed by another window; cannot inject delivery in read-only preview.")
			a.statusMsg = msg
			a.notifyToast(a.tr("只读预览模式", "Read-Only Preview"), msg, "warning")
		}
		return false
	}
	if guard.blocked {
		if !isAutoWake {
			a.statusMsg = guard.toastMsg
			a.notifyToast(guard.toastTitle, guard.toastMsg, guard.toastTone)
		}
		return false
	}

	spec := guard.targetSpec
	parentReadOnly := parentSnap.ForceReadOnly ||
		parentSnap.Mode == ai.ModeAsk ||
		parentSnap.Mode == ai.ModePlan ||
		parentSnap.Approval == ai.ApprovalReadOnly ||
		(spec != nil && spec.Permission == ai.PermReadOnly)
	isManagedWritableTarget := spec != nil && !parentReadOnly &&
		(spec.Location == ai.LocationLive || spec.Location == ai.LocationWorktree)
	isWritableLive := isManagedWritableTarget && spec.Location == ai.LocationLive
	if isManagedWritableTarget {
		a.syncMu.Lock()
		launching := a.ai.liveLaunching != nil && a.ai.liveLaunching[spec.TargetID]
		a.syncMu.Unlock()
		if launching {
			if !isAutoWake {
				msg := a.tr("父对话仍在执行中，结果已保留在待确认条中，待空闲后再读取", "Parent conversation is still running; result stays in the pending bar until idle.")
				a.statusMsg = msg
				a.notifyToast(a.tr("父对话正在执行", "Parent Conversation Busy"), msg, "info")
			}
			return false
		}
	}

	// 2. Idempotency pre-check: if the session already accepted deliveryID (e.g.
	//    after a prior persist-ack failure or restart), seal Delivered without a second send.
	if mgr.HasAcceptedDelivery(parentSessID, deliveryID) {
		ackErr := hub.Delegations().AckDelivery(parentSessID, deliveryID)
		if errors.Is(ackErr, ai.ErrDeliveryAlreadyConsumed) || errors.Is(ackErr, ai.ErrDeliveryNotFound) {
			return false
		}
		if errors.Is(ackErr, ai.ErrDeliveryNotClaimed) {
			claimed, claimErr := hub.Delegations().ClaimDelivery(parentSessID, deliveryID)
			if claimErr != nil || claimed == nil {
				return false
			}
			if hub.Delegations().ConfirmDeliveredWithToken(deliveryID, claimed.ClaimToken) {
				ackErr = nil
			} else {
				ackErr = hub.Delegations().AckDeliveryWithToken(parentSessID, deliveryID, claimed.ClaimToken)
				if errors.Is(ackErr, ai.ErrDeliveryAlreadyConsumed) {
					return false
				}
				if ackErr == nil {
					hub.Delegations().ConfirmDeliveredWithToken(deliveryID, claimed.ClaimToken)
				}
			}
		}
		if ackErr != nil {
			a.notifyToast(
				a.tr("回传确认状态未持久化", "Delivery Ack Not Persisted"),
				a.tr("结果已送达，但持久化确认状态失败", "Result was delivered, but persisting acknowledgment failed."),
				"warning",
			)
		}
		a.ai.sessionsDirty.Store(true)
		return true
	}

	// 2b. Synchronous pre-flight BEFORE claiming or mutating Hub TargetSpec:
	//     reject closed manager, busy/blocked session, or detached ScopeRoot with
	//     zero Hub mutations so parent RunID and valid LastVerifySnapshot stay untouched.
	if mgr.IsClosed() || mgr.IsRunning(parentSessID) || mgr.BlockingCount(parentSessID) > 0 {
		return false
	}
	if !a.preflightDeliveryScopeRoot(curEng, parentSnap, spec, isAutoWake) {
		return false
	}

	// 3. Atomic Claim (two-phase: Claim -> [Pin Members + Lock + Rotate + Re-verify] -> SendDeliveryIfIdle -> AckDeliveryWithToken / Release).
	dlv, err := hub.Delegations().ClaimDelivery(parentSessID, deliveryID)
	if err != nil {
		if !isAutoWake && !errors.Is(err, ai.ErrDeliveryAlreadyConsumed) && !errors.Is(err, ai.ErrDeliveryAlreadyClaimed) {
			a.notifyToast(a.tr("无法读取回传结果", "Could Not Read Delivery"), err.Error(), "error")
		}
		return false
	}
	if dlv == nil || dlv.ParentSessionID != parentSessID {
		if dlv != nil {
			_ = hub.Delegations().ReleaseDelivery(dlv.ParentSessionID, dlv.DeliveryID, "parent_session_mismatch")
		}
		return false
	}
	claimToken := dlv.ClaimToken
	// Never spin an auto-wake loop on a delivery that already failed before
	// transport handoff; keep it preserved for explicit manual retry after fix.
	if isAutoWake && (strings.TrimSpace(dlv.LastError) != "" || strings.HasPrefix(dlv.HoldReason, "delivery_unsent")) {
		hub.Delegations().ReleaseDeliveryWithToken(deliveryID, claimToken)
		return false
	}

	// For auto-wake deliveries, capture pinned (TargetID, RunID, Version) for every
	// member BEFORE touching Live write lock or rotating parent RunID.
	var pinnedMembers []deliveryMemberTargetPin
	var expectedParentRunID string
	if isAutoWake {
		var valid bool
		pinnedMembers, valid = snapshotDeliveryTargetsValid(hub, dlv)
		if !valid {
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "group_member_target_invalidated")
			return false
		}
		for _, did := range dlv.DelegationIDs {
			if dRec, ok := hub.Delegations().Delegation(did); ok && dRec != nil {
				if wantRun := strings.TrimSpace(dRec.ParentRunID); wantRun != "" {
					expectedParentRunID = wantRun
					break
				}
			}
		}
		if expectedParentRunID != "" && a.currentTargetRunIDForSessionWithMgrHub(mgr, hub, parentSessID) != expectedParentRunID {
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "parent_run_changed")
			return false
		}
		if isManagedWritableTarget {
			if curParent := reclaimExitedVerifyOp(hub, spec.TargetID); curParent != nil && (curParent.VerifyState == ai.VerifyVerifying || strings.TrimSpace(curParent.ActiveVerifyOpID) != "") {
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "parent_verifying")
				return false
			}
		}
	}

	// 4. Direct atomic idle-only send (NEVER leaks into queuedPrompts or composer draft).
	backendID := parentSnap.BackendID
	if mgr.Backend(backendID) == nil {
		bID, bKind, model := a.defaultAIBackendAndModel()
		backendID = bID
		if err := mgr.UpdateSessionErr(parentSnap.ID, func(s *ai.Session) {
			s.BackendID = bID
			s.BackendKind = bKind
			if s.Model == "" {
				s.Model = model
			}
		}); err != nil {
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "backend_update_failed: "+err.Error())
			if !isAutoWake {
				a.notifySessionUpdateError(err)
			}
			return false
		}
		if refreshed, ok := mgr.SessionSnapshot(parentSnap.ID); ok {
			parentSnap = refreshed
		}
	}
	if mgr.Backend(backendID) == nil {
		_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "backend_unavailable")
		if !isAutoWake {
			a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), fmt.Sprintf(a.tr("未找到 AI 后端 %q", "AI backend %q not found"), backendID), "error")
		}
		return false
	}
	if parentSnap.Approval == "" {
		pol := a.defaultAIApproval()
		if err := a.backfillLegacyEmptyApproval(mgr, parentSnap.ID, pol); err != nil {
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "approval_update_failed: "+err.Error())
			if !isAutoWake {
				a.notifySessionUpdateError(err)
			}
			return false
		}
		if refreshed, ok := mgr.SessionSnapshot(parentSnap.ID); ok {
			parentSnap = refreshed
		}
	}

	prompt := ai.FormatDeliveryPrompt(*dlv)
	parentSessEpoch := mgr.SessionEpoch(parentSessID)

	var (
		targetID         string
		slotDir          string
		wtWorkdir        string
		nextRunID        string
		prevSpecSnapshot *ai.TargetSpec
		rotatedVer       int64
		acquiredLiveLock bool
		liveHandle       *liveRunHandle
		promptOrigin     = captureUnsentPromptOriginWithMgr(mgr, parentSnap, spec)
	)
	if parentSessEpoch != 0 {
		promptOrigin.SessionEpoch = parentSessEpoch
	}
	if isManagedWritableTarget {
		targetID = spec.TargetID
		if isWritableLive {
			slotDir = canonicalRawWorkspaceKey(guard.effectiveDir)
			if slotDir == "" {
				slotDir = canonicalRawWorkspaceKey(spec.Workdir)
			}
			if slotDir == "" {
				slotDir = canonicalRawWorkspaceKey(spec.RepoCanonicalID)
			}
		} else {
			wtWorkdir = rawWorkspacePath(guard.effectiveDir)
			if wtWorkdir == "" {
				wtWorkdir = rawWorkspacePath(spec.Workdir)
			}
		}

		a.syncMu.Lock()
		if a.ai.liveLaunching != nil && a.ai.liveLaunching[targetID] {
			a.syncMu.Unlock()
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "parent_busy_or_launching")
			if !isAutoWake {
				msg := a.tr("父对话仍在执行中，结果已保留在待确认条中，待空闲后再读取", "Parent conversation is still running; result stays in the pending bar until idle.")
				a.statusMsg = msg
				a.notifyToast(a.tr("父对话正在执行", "Parent Conversation Busy"), msg, "info")
			}
			return false
		}
		if a.ai.liveLaunching == nil {
			a.ai.liveLaunching = make(map[string]bool)
		}
		if a.ai.liveDeliveryActive == nil {
			a.ai.liveDeliveryActive = make(map[string]bool)
		}
		a.ai.liveLaunching[targetID] = true
		a.ai.liveDeliveryActive[targetID] = true
		a.syncMu.Unlock()

		clearLaunching := func() {
			a.syncMu.Lock()
			delete(a.ai.liveLaunching, targetID)
			delete(a.ai.liveDeliveryActive, targetID)
			droppedPending, droppedMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
			a.syncMu.Unlock()
			if len(droppedPending) > 0 {
				eligDropped, staleDropped, _, _, _, _ := resolveManagedLiveFollowUps(mgr, parentSessID, droppedPending, droppedMeta, backendID)
				if len(staleDropped) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
					addPendingReconfirmEntriesIdempotent(mgr, parentSessID, staleDropped...)
				}
				if len(eligDropped) > 0 {
					recs := recoveredItemsFromManagedLiveFollowUps(eligDropped, droppedMeta, targetID, nextRunID, promptOrigin)
					a.recoverUnsentRecoveredItemsForSession(mgr, parentSessID, recs, false)
				}
			}
		}

		nextRunID = ai.NewRunID()
		winID := a.windowID()
		if isWritableLive && slotDir != "" {
			holder := hub.Scheduler().HolderEntry(slotDir)
			alreadyHolds := holder != nil && holder.TargetID == targetID
			if alreadyHolds && (spec.ExecState == ai.ExecRunning || spec.ExecState == ai.ExecStarting || spec.ExecState == ai.ExecStopping || (holder.RunID != "" && holder.RunID != nextRunID)) {
				clearLaunching()
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "live_write_lock_busy")
				if !isAutoWake {
					msg := a.tr("当前工作区已有另一个 Live 写任务持有独占写锁，结果已保留在待确认条中", "Another Live write task holds the exclusive write lock for this workspace; result stays in the pending bar.")
					a.statusMsg = msg
					a.notifyToast(a.tr("工作区写锁被占用", "Workspace Write Lock Held"), msg, "warning")
				}
				return false
			}
			rawWorkdir := guard.effectiveDir
			if rawWorkdir == "" {
				rawWorkdir = rawWorkspacePath(spec.Workdir)
			}
			if rawWorkdir == "" {
				rawWorkdir = rawWorkspacePath(spec.RepoCanonicalID)
			}
			rawWorkdir = preserveRawWorkspaceAlias(a.activeEngine(), rawWorkdir)
			rawRepoRoot := guard.effectiveRepo
			if rawRepoRoot == "" {
				rawRepoRoot = rawWorkdir
			}
			rawRepoRoot = preserveRawWorkspaceAlias(a.activeEngine(), rawRepoRoot)
			livePhysID := a.captureLiveExecutionDirIdentity(rawWorkdir, rawRepoRoot)
			if physErr := livePhysID.verify(); physErr != nil {
				clearLaunching()
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "live_physical_dir_drift")
				if !isAutoWake {
					msg := a.launchIneligibleMessage("live_physical_dir_drift")
					a.statusMsg = msg
					a.notifyToast(a.tr("Live 目录身份漂移", "Live Directory Identity Drift"), msg, "warning")
				}
				return false
			}
			slotKey, granted, _ := hub.Scheduler().AcquireOrQueueEntryKey(slotDir, ai.LiveWriteEntry{
				TargetID:      targetID,
				RunID:         nextRunID,
				SessionID:     parentSessID,
				Prompt:        prompt,
				OwnerWindowID: winID,
			})
			if !granted {
				hub.Scheduler().RemoveFromQueue(slotDir, targetID)
				clearLaunching()
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "live_write_lock_busy")
				if !isAutoWake {
					msg := a.tr("当前工作区已有另一个 Live 写任务持有独占写锁，结果已保留在待确认条中", "Another Live write task holds the exclusive write lock for this workspace; result stays in the pending bar.")
					a.statusMsg = msg
					a.notifyToast(a.tr("工作区写锁被占用", "Workspace Write Lock Held"), msg, "warning")
				}
				return false
			}
			if slotKey != "" {
				slotDir = slotKey
			}
			acquiredLiveLock = true
			liveHandle = reserveLiveRunHandle(slotDir, targetID, nextRunID, winID, mgr, parentSessID, nil)
			a.bindLivePhysicalDirIdentity(parentSessID, targetID, nextRunID, livePhysID)
		}

		var rotateErr error
		var parentRunDrifted bool
		var parentVerifying bool
		var ownershipLostBeforeRotate bool
		var ineligibleReason string
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(targetID)
			if isAutoWake && latest != nil && (latest.VerifyState == ai.VerifyVerifying || strings.TrimSpace(latest.ActiveVerifyOpID) != "") {
				latest = reclaimExitedVerifyOp(hub, targetID)
			}
			if latest == nil {
				rotateErr = ai.ErrVersionConflict
				break
			}
			if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, latest, parentSessID, guard.effectiveDir, true); !ok {
				if reason == "window_ownership_lost" {
					ownershipLostBeforeRotate = true
				} else {
					ineligibleReason = reason
				}
				break
			}
			if isAutoWake && expectedParentRunID != "" && latest.RunID != expectedParentRunID {
				parentRunDrifted = true
				break
			}
			if isAutoWake && (latest.VerifyState == ai.VerifyVerifying || strings.TrimSpace(latest.ActiveVerifyOpID) != "") {
				parentVerifying = true
				break
			}
			origSnap := latest.Clone()
			prevRunID := latest.RunID
			prevVer := latest.Version
			updated := latest.Clone()
			updated.RunID = nextRunID
			updated.ExecState = ai.ExecRunning
			updated.InvalidateVerification()
			updated.Version = prevVer + 1
			updated.UpdatedAt = time.Now()
			rotateErr = hub.ReplaceTargetRun(updated, prevRunID, prevVer)
			if rotateErr == nil {
				prevSpecSnapshot = origSnap
				rotatedVer = updated.Version
				promptOrigin = captureUnsentPromptOriginWithMgr(mgr, parentSnap, updated)
				if parentSessEpoch != 0 {
					promptOrigin.SessionEpoch = parentSessEpoch
				}
				break
			}
			if !errors.Is(rotateErr, ai.ErrVersionConflict) {
				break
			}
		}
		if ownershipLostBeforeRotate || ineligibleReason != "" || parentRunDrifted || parentVerifying || rotateErr != nil {
			if liveHandle != nil {
				liveHandle.abortBeforeLaunch()
			}
			var nextEntry *ai.LiveWriteEntry
			var hasNext bool
			a.syncMu.Lock()
			if acquiredLiveLock {
				nextEntry, hasNext = hub.Scheduler().CompleteRunAndTakeNext(slotDir, targetID, nextRunID)
			}
			delete(a.ai.liveLaunching, targetID)
			delete(a.ai.liveDeliveryActive, targetID)
			droppedPending, droppedMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
			a.syncMu.Unlock()
			if len(droppedPending) > 0 {
				eligDropped, staleDropped, _, _, _, _ := resolveManagedLiveFollowUps(mgr, parentSessID, droppedPending, droppedMeta, backendID)
				if len(staleDropped) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
					addPendingReconfirmEntriesIdempotent(mgr, parentSessID, staleDropped...)
				}
				if len(eligDropped) > 0 {
					recs := recoveredItemsFromManagedLiveFollowUps(eligDropped, droppedMeta, targetID, nextRunID, promptOrigin)
					a.recoverUnsentRecoveredItemsForSession(mgr, parentSessID, recs, false)
				}
			}
			if hasNext && nextEntry != nil {
				go dispatchWokenLiveWriteEntry(hub, a, slotDir, nextEntry)
			}
			switch {
			case ownershipLostBeforeRotate:
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "window_ownership_lost")
				if !isAutoWake {
					msg := a.tr("当前仓库已由其他窗口接管，只读预览不可注入回传结果，请前往所属窗口操作", "This repository is managed by another window; cannot inject delivery in read-only preview.")
					a.statusMsg = msg
					a.notifyToast(a.tr("只读预览模式", "Read-Only Preview"), msg, "warning")
				}
			case ineligibleReason != "":
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, ineligibleReason)
				if !isAutoWake {
					msg := a.launchIneligibleMessage(ineligibleReason)
					a.statusMsg = msg
					a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), msg, "warning")
				}
			case parentVerifying:
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "parent_verifying")
			case parentRunDrifted:
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "parent_run_changed")
			default:
				_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "target_run_rotate_failed")
				if !isAutoWake {
					a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), rotateErr.Error(), "warning")
				}
			}
			return false
		}
	}

	rollbackManagedTarget := func(postLaunch bool) {
		if !isManagedWritableTarget {
			return
		}
		if liveHandle != nil {
			if postLaunch {
				liveHandle.finish()
			} else {
				liveHandle.abortBeforeLaunch()
			}
		}
		rollbackManagedTargetRun(hub, targetID, nextRunID, rotatedVer, prevSpecSnapshot)
		var nextEntry *ai.LiveWriteEntry
		var hasNext bool
		a.syncMu.Lock()
		if acquiredLiveLock {
			nextEntry, hasNext = hub.Scheduler().CompleteRunAndTakeNext(slotDir, targetID, nextRunID)
		}
		delete(a.ai.liveLaunching, targetID)
		delete(a.ai.liveDeliveryActive, targetID)
		droppedPending, droppedMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
		a.syncMu.Unlock()
		if len(droppedPending) > 0 {
			eligDropped, staleDropped, _, _, _, _ := resolveManagedLiveFollowUps(mgr, parentSessID, droppedPending, droppedMeta, backendID)
			if len(staleDropped) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
				addPendingReconfirmEntriesIdempotent(mgr, parentSessID, staleDropped...)
			}
			if len(eligDropped) > 0 {
				recs := recoveredItemsFromManagedLiveFollowUps(eligDropped, droppedMeta, targetID, nextRunID, promptOrigin)
				a.recoverUnsentRecoveredItemsForSession(mgr, parentSessID, recs, false)
			}
		}
		if hasNext && nextEntry != nil {
			go dispatchWokenLiveWriteEntry(hub, a, slotDir, nextEntry)
		}
	}

	// Final accept-point serialization check (IMMEDIATELY AFTER parent ReplaceTargetRun
	// and IMMEDIATELY BEFORE SendDeliveryIfIdle): re-verify window liveness, manager
	// identity, dual-root ownership, Live write slot & liveRunHandle lease for BOTH
	// auto-wake and manual confirmation, plus auto-wake member pins & parent version,
	// without holding Hub lock across any callback.
	var watchCtx context.Context
	var watchCancel context.CancelFunc
	watchCancelTransferred := false
	if isManagedWritableTarget {
		watchCtx, watchCancel = context.WithCancel(context.Background())
		defer func() {
			if !watchCancelTransferred {
				watchCancel()
			}
		}()
	}

	rejectReason := ""
	switch {
	case a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr:
		rejectReason = "window_closing"
	case parentSessEpoch != 0 && mgr.SessionEpoch(parentSessID) != parentSessEpoch:
		rejectReason = "session_not_found"
	case isWritableLive && slotDir != "" && !hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID):
		rejectReason = "window_closing"
	case isWritableLive && ((liveHandle != nil && liveHandle.verifyOrDrifted() != nil) || a.verifyLiveTargetPhysicalIdentity(parentSessID) != nil):
		rejectReason = "live_physical_dir_drift"
	}
	if rejectReason == "" {
		if policy, hasPolicy := mgr.LatestEffectivePolicy(parentSessID); hasPolicy && policy.Initialized {
			switch {
			case policy.Deleted:
				rejectReason = "session_not_found"
			case policy.PendingRebind:
				rejectReason = "rebind_in_progress"
			case !parentReadOnly && (policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan || policy.Approval == ai.ApprovalReadOnly):
				rejectReason = "session_readonly_drift"
			default:
				if reason := sessionPolicyBindingDriftReason(parentSnap, policy, !parentReadOnly); reason != "" {
					rejectReason = reason
				}
			}
		}
	}
	if rejectReason == "" && isManagedWritableTarget {
		curParent := hub.Target(targetID)
		switch {
		case curParent == nil || curParent.RunID != nextRunID:
			rejectReason = "parent_run_changed"
		case curParent.ExecState == ai.ExecCanceled || curParent.ExecState == ai.ExecInterrupted || curParent.ExecState == ai.ExecStopping || curParent.ExecState.IsTerminal():
			rejectReason = "window_closing"
		default:
			if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, curParent, parentSessID, guard.effectiveDir, true); !ok {
				rejectReason = reason
			} else if isAutoWake && curParent.Version != rotatedVer {
				rejectReason = "group_member_target_invalidated"
			}
		}
	} else if rejectReason == "" {
		if (parentRepo != "" && hub.EffectiveReviewAccess(hubAccessRootKey(parentRepo), a.windowID()) != ai.AccessManage) ||
			(guard.effectiveDir != "" && !sameRawWorkspaceDir(guard.effectiveDir, parentRepo) && hub.EffectiveReviewAccess(hubAccessRootKey(guard.effectiveDir), a.windowID()) != ai.AccessManage) {
			rejectReason = "window_ownership_lost"
		}
	}
	if rejectReason == "" && isAutoWake {
		if a.isParentManuallyStopped(parentSessID) || !verifyDeliveryTargetsPinned(hub, dlv, pinnedMembers) {
			rejectReason = "group_member_target_invalidated"
		}
	}
	if rejectReason == "" && liveHandle != nil {
		if !liveHandle.beginLaunch(watchCancel) {
			rejectReason = "window_closing"
		}
	}
	if rejectReason != "" {
		if watchCancel != nil {
			watchCancel()
		}
		rollbackManagedTarget(false)
		_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, rejectReason)
		if !isAutoWake && rejectReason == "window_ownership_lost" {
			msg := a.tr("当前仓库已由其他窗口接管，只读预览不可注入回传结果，请前往所属窗口操作", "This repository is managed by another window; cannot inject delivery in read-only preview.")
			a.statusMsg = msg
			a.notifyToast(a.tr("只读预览模式", "Read-Only Preview"), msg, "warning")
		}
		return false
	}

	// SendDeliveryIfIdleWithOutcome atomically validates idle, blocking count == 0,
	// detached ScopeRoot, duplicate deliveryID, durably persists AcceptedDeliveryIDs,
	// fires onAdmitted(nil) once post-notify admission and worktree checks succeed
	// right before backend.RunTurn, and reports the authoritative terminal
	// DeliveryAttempt (Delivered, GuaranteedUnsent, or Unknown) tagged with
	// claimToken so GuaranteedUnsent deliveries are compensated back to Pending
	// while handed-off/unknown deliveries are permanently sealed.
	unboundRunID := ""
	if isManagedWritableTarget {
		registerActiveTurnRun(parentSessID, targetID, nextRunID)
	} else {
		unboundRunID = "delivery:" + deliveryID + ":" + claimToken
		registerActiveTurnRun(parentSessID, "", unboundRunID)
	}
	var attemptMu sync.Mutex
	var outcomeSeen bool
	var seenOutcome ai.DeliveryOutcome
	onOutcome := func(att ai.DeliveryAttempt) {
		attemptMu.Lock()
		outcomeSeen = true
		seenOutcome = att.Outcome
		attemptMu.Unlock()
		// Immediately apply terminal outcome (sealing Delivered/Unknown even
		// if AckDeliveryWithToken has not run yet, or compensating
		// GuaranteedUnsent strictly by (parentSession, parentDeleteEpoch, token)).
		a.applyDeliveryOutcomeToHub(hub, att, isAutoWake)
	}
	admittedCh := make(chan error, 1)
	sendErr := mgr.SendDeliveryIfIdleWithOutcome(watchCtx, parentSess, backendID, prompt, nil, deliveryID, claimToken, func(err error) {
		select {
		case admittedCh <- err:
		default:
		}
	}, onOutcome)
	if sendErr != nil {
		if isManagedWritableTarget {
			unregisterActiveTurnRun(parentSessID, nextRunID)
		} else if unboundRunID != "" {
			unregisterActiveTurnRun(parentSessID, unboundRunID)
		}
		if watchCancel != nil {
			watchCancel()
		}
		rollbackManagedTarget(true)
		switch {
		case errors.Is(sendErr, ai.ErrSessionBusy), errors.Is(sendErr, ai.ErrSessionBlocked):
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "parent_busy_or_blocked")
			if !isAutoWake {
				msg := a.tr("父对话正忙或存在待处理确认，结果已保留在待确认条中", "Parent conversation is busy or blocked; result stays in the pending bar.")
				a.statusMsg = msg
				a.notifyToast(a.tr("父对话暂不可注入", "Parent Conversation Busy"), msg, "info")
			}
			return false
		case errors.Is(sendErr, ai.ErrDeliveryAlreadyAccepted):
			// Already durably accepted earlier: do NOT re-send; seal Delivered idempotently.
			if !hub.Delegations().ConfirmDeliveredWithToken(deliveryID, claimToken) {
				ackErr := hub.Delegations().AckDeliveryWithToken(parentSessID, deliveryID, claimToken)
				if ackErr == nil {
					hub.Delegations().ConfirmDeliveredWithToken(deliveryID, claimToken)
				} else if !errors.Is(ackErr, ai.ErrDeliveryAlreadyConsumed) {
					a.notifyToast(
						a.tr("回传确认状态未持久化", "Delivery Ack Not Persisted"),
						a.tr("结果已送达，但持久化确认状态失败", "Result was delivered, but persisting acknowledgment failed."),
						"warning",
					)
				}
			}
			a.ai.sessionsDirty.Store(true)
			return true
		default:
			_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, "send_failed: "+sendErr.Error())
			if !isAutoWake {
				a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), sendErr.Error(), "error")
			}
			return false
		}
	}

	// Capture exitCh synchronously right after SendDeliveryIfIdleWithOutcome returns nil
	// and BEFORE waiting on admittedCh so we track this exact turn even if it finishes fast.
	exitCh := mgr.SessionExitChan(parentSessID)

	// If window-close cancellation arrived between beginLaunch and SendDeliveryIfIdleWithOutcome,
	// immediately cancel the just-started turn BEFORE admission completes so the gate rejects
	// prior to backend entry.
	if liveHandle != nil && liveHandle.isCancelRequested() {
		mgr.Cancel(parentSessID)
	}

	// Wait for the one-shot backend admission signal (runs immediately before
	// backend.RunTurn; NEVER waits for backend execution to finish).
	var admittedErr error
	var watchDone <-chan struct{}
	if watchCtx != nil {
		watchDone = watchCtx.Done()
	}
	select {
	case admittedErr = <-admittedCh:
	case <-watchDone:
		mgr.Cancel(parentSessID)
		select {
		case admittedErr = <-admittedCh:
		case <-exitCh:
			select {
			case admittedErr = <-admittedCh:
			default:
				admittedErr = watchCtx.Err()
				if admittedErr == nil {
					admittedErr = context.Canceled
				}
			}
		}
	}
	if admittedErr != nil {
		// Wait for the rejected turn goroutine's quick teardown (rt.Running=false)
		// so AcceptedDeliveryIDs rollback is fully settled and immediate retry succeeds.
		<-exitCh
		if isManagedWritableTarget {
			unregisterActiveTurnRun(parentSessID, nextRunID)
		} else if unboundRunID != "" {
			unregisterActiveTurnRun(parentSessID, unboundRunID)
		}
		if watchCancel != nil {
			watchCancel()
		}
		rollbackManagedTarget(true)
		reason, isPreBackend := isPreBackendRejectError(admittedErr)
		releaseReason := "pre_backend_rejected: " + admittedErr.Error()
		if isPreBackend && reason != "" {
			releaseReason = "pre_backend_rejected: " + reason
		}
		_ = hub.Delegations().ReleaseDelivery(parentSessID, deliveryID, releaseReason)
		if !isAutoWake && !a.winClosed.Load() {
			msg := admittedErr.Error()
			if isPreBackend && reason != "" {
				msg = a.launchIneligibleMessage(reason)
			}
			a.statusMsg = msg
			a.notifyToast(a.tr("无法注入回传结果", "Could Not Inject Delivery"), msg, "warning")
		}
		a.ai.sessionsDirty.Store(true)
		return false
	}

	// 5. Ack ONLY after backend admission genuinely succeeded, synchronized with
	//    onOutcome so a fast GuaranteedUnsent compensation is never overwritten
	//    by a stale ACK and a fast Delivered/Unknown outcome remains permanently
	//    sealed (idempotent ConfirmDeliveredWithToken + AckDeliveryWithToken).
	attemptMu.Lock()
	alreadyUnsent := outcomeSeen && seenOutcome == ai.DeliveryOutcomeGuaranteedUnsent
	alreadyHandedOff := outcomeSeen && (seenOutcome == ai.DeliveryOutcomeDelivered || seenOutcome == ai.DeliveryOutcomeUnknown)
	attemptMu.Unlock()
	var ackErr error
	var confirmed bool
	if !alreadyUnsent {
		if alreadyHandedOff {
			confirmed = hub.Delegations().ConfirmDeliveredWithToken(deliveryID, claimToken)
			ackErr = hub.Delegations().AckDeliveryWithToken(parentSessID, deliveryID, claimToken)
		} else {
			ackErr = hub.Delegations().AckDeliveryWithToken(parentSessID, deliveryID, claimToken)
			attemptMu.Lock()
			becameUnsent := outcomeSeen && seenOutcome == ai.DeliveryOutcomeGuaranteedUnsent
			becameHandedOff := outcomeSeen && (seenOutcome == ai.DeliveryOutcomeDelivered || seenOutcome == ai.DeliveryOutcomeUnknown)
			attemptMu.Unlock()
			if becameUnsent {
				alreadyUnsent = true
			} else if becameHandedOff {
				confirmed = hub.Delegations().ConfirmDeliveredWithToken(deliveryID, claimToken)
			}
		}
	}
	if !alreadyUnsent && !confirmed && ackErr != nil && !errors.Is(ackErr, ai.ErrDeliveryAlreadyConsumed) {
		a.notifyToast(
			a.tr("回传确认状态未持久化", "Delivery Ack Not Persisted"),
			a.tr("结果已送达，但持久化确认状态失败", "Result was delivered, but persisting acknowledgment failed."),
			"warning",
		)
	}
	a.ai.sessionsDirty.Store(true)

	// 6. For writable Live/Worktree parent targets, hold ownership until the turn
	//    (and any queued user follow-ups) genuinely exits via SessionExitChan.
	//    For unbound parent targets, unregister the active delivery run only
	//    after exitCh closes (guaranteed after onOutcome compensation settles).
	if !isManagedWritableTarget && unboundRunID != "" {
		go func(sid, rid string, ch <-chan struct{}) {
			if ch != nil {
				<-ch
			}
			unregisterActiveTurnRun(sid, rid)
		}(parentSessID, unboundRunID, exitCh)
	}
	if isManagedWritableTarget {
		watchCancelTransferred = true
		cancelKey := "delivery:" + targetID + ":" + nextRunID
		a.registerDelegateCancel(cancelKey, parentSessID, watchCancel)
		go func() {
			defer func() {
				watchCancel()
				a.clearDelegateCancel(cancelKey)
				if liveHandle != nil {
					liveHandle.finish()
				}
				unregisterActiveTurnRun(parentSessID, nextRunID)
			}()
			var liveDriftDetected bool
			var pendingIdentityInvalid bool
			checkLivePhysDrifted := func() bool {
				if !isWritableLive {
					return false
				}
				if liveHandle != nil && liveHandle.verifyOrDrifted() != nil {
					liveDriftDetected = true
					pendingIdentityInvalid = true
					return true
				}
				if err := a.verifyLiveTargetPhysicalIdentity(parentSessID); err != nil {
					if liveHandle != nil {
						liveHandle.markPhysicalDrifted(err.Error())
					}
					liveDriftDetected = true
					pendingIdentityInvalid = true
					return true
				}
				return false
			}

			var canceledDuringDelivery bool
			select {
			case <-exitCh:
			case <-watchCtx.Done():
				canceledDuringDelivery = true
				mgr.Cancel(parentSessID)
				select {
				case <-exitCh:
				default:
					if !checkLivePhysDrifted() {
						updateTargetExecStateCASRun(hub, targetID, nextRunID, ai.ExecStopping)
					}
					<-exitCh
				}
			}

			execState := ai.ExecCompleted
			if checkLivePhysDrifted() {
				execState = ai.ExecInterrupted
			} else if canceledDuringDelivery {
				execState = ai.ExecCanceled
			} else if snap, _, _, ok := mgr.SnapshotSession(parentSessID); ok {
				if deliveryID != "" && !slices.Contains(snap.AcceptedDeliveryIDs, deliveryID) {
					execState = ai.ExecInterrupted
				} else {
					for i := len(snap.Messages) - 1; i >= 0; i-- {
						if snap.Messages[i].Role == "assistant" {
							if strings.TrimSpace(snap.Messages[i].Error) != "" {
								execState = ai.ExecFailed
							}
							break
						}
					}
				}
			}

			curBackendID := backendID
			var followErr error
			var followRejectReason string
			var followPreBackendRejected bool
			var nextEntry *ai.LiveWriteEntry
			var hasNext bool
			var cancelledPending []ai.QueuedPrompt
			canFollowUp := func() bool {
				if checkLivePhysDrifted() {
					return false
				}
				if parentSessEpoch != 0 && mgr.SessionEpoch(parentSessID) != parentSessEpoch {
					pendingIdentityInvalid = true
					return false
				}
				if watchCtx.Err() != nil || (liveHandle != nil && liveHandle.isCancelRequested()) {
					return false
				}
				if a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
					return false
				}
				if isWritableLive && slotDir != "" && !hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID) {
					return false
				}
				cur := hub.Target(targetID)
				if cur == nil || cur.RunID != nextRunID || cur.ExecState.IsTerminal() || cur.ExecState == ai.ExecStopping {
					return false
				}
				if policy, hasPolicy := mgr.LatestEffectivePolicy(parentSessID); hasPolicy && policy.Initialized {
					if policy.Deleted || policy.PendingRebind || policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan || policy.Approval == ai.ApprovalReadOnly {
						return false
					}
					if sessionPolicyBindingDriftReason(parentSnap, policy, true) != "" {
						return false
					}
				}
				ok, reason := a.canLaunchManagedTargetWithPolicy(hub, cur, parentSessID, guard.effectiveDir, true)
				if !ok && isWorktreeIdentityReason(reason) {
					pendingIdentityInvalid = true
				}
				return ok
			}
			for {
				if execState == ai.ExecCompleted && canFollowUp() {
					if pending, pendingMeta := a.takeLivePendingFollowUpsWithMeta(targetID); len(pending) > 0 {
						eligible, stale, resolvedBID, resolvedInst, resolvedModel, resolvedContextEpoch := resolveManagedLiveFollowUps(mgr, parentSessID, pending, pendingMeta, curBackendID)
						if len(stale) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
							addPendingReconfirmEntriesIdempotent(mgr, parentSessID, stale...)
							a.ai.sessionsDirty.Store(true)
						}
						if len(eligible) > 0 {
							curBackendID = resolvedBID
							if firstMeta, ok := pendingMeta[eligible[0].ID]; ok && firstMeta.origin.HasOrigin {
								promptOrigin = firstMeta.origin
								promptOrigin.Scope = firstMeta.origin.Scope.Clone()
							} else if curSnap, ok := mgr.SessionSnapshot(parentSessID); ok {
								promptOrigin = captureUnsentPromptOriginWithMgr(mgr, curSnap, hub.Target(targetID))
								if parentSessEpoch != 0 {
									promptOrigin.SessionEpoch = parentSessEpoch
								}
							}
							curPrompt, curAttach := ai.MergeQueuedPrompts(eligible)
							runCtx := ai.WithExpectedContextEpoch(ai.WithExpectedBackendID(ai.WithExpectedModel(ai.WithExpectedBackendInst(watchCtx, resolvedInst), resolvedModel), resolvedBID), resolvedContextEpoch)
							beforeReconfirmMatches := countMatchingPendingEntries(mgr.PendingReconfirmEntries(parentSessID), curPrompt, curAttach)
							if !isWritableLive && wtWorkdir != "" {
								followErr = mgr.SendPromptInWorktreeWait(runCtx, parentSess, curBackendID, curPrompt, curAttach, wtWorkdir)
							} else {
								followErr = mgr.SendPromptWait(runCtx, parentSess, curBackendID, curPrompt, curAttach)
							}
							if followErr == nil {
								if checkLivePhysDrifted() {
									execState = ai.ExecInterrupted
								} else {
									continue
								}
							} else {
								preBackendRejected := ai.IsPreBackendRejection(followErr)
								reason, uiPreBackend := isPreBackendRejectError(followErr)
								if !preBackendRejected {
									reason = ""
									uiPreBackend = false
								}
								followPreBackendRejected = preBackendRejected
								if preBackendRejected {
									followRejectReason = reason
									if isWorktreeIdentityReason(reason) {
										pendingIdentityInvalid = true
									}
									if strings.TrimSpace(curPrompt) != "" || len(curAttach) > 0 {
										if countMatchingPendingEntries(mgr.PendingReconfirmEntries(parentSessID), curPrompt, curAttach) <= beforeReconfirmMatches {
											if errors.Is(followErr, ai.ErrSessionPolicyDrift) && !a.winClosed.Load() && !mgr.IsClosed() {
												addPendingReconfirmEntriesIdempotent(mgr, parentSessID, eligible...)
												a.ai.sessionsDirty.Store(true)
											} else {
												cancelledPending = append(cancelledPending, eligible...)
											}
										}
									}
								}
								if errors.Is(followErr, ai.ErrWorktreeUnavailable) {
									pendingIdentityInvalid = true
								}
								if errors.Is(followErr, ai.ErrTurnStillStopping) {
									if !checkLivePhysDrifted() {
										updateTargetExecStateCASRun(hub, targetID, nextRunID, ai.ExecStopping)
									}
									<-mgr.SessionExitChan(parentSessID)
									if checkLivePhysDrifted() || liveDriftDetected {
										execState = ai.ExecInterrupted
									} else {
										execState = ai.ExecCanceled
									}
								} else {
									<-mgr.SessionExitChan(parentSessID)
									if checkLivePhysDrifted() || liveDriftDetected {
										execState = ai.ExecInterrupted
									} else if preBackendRejected {
										if errors.Is(followErr, context.Canceled) && !uiPreBackend {
											execState = ai.ExecCanceled
										} else {
											execState = ai.ExecInterrupted
										}
									} else if errors.Is(followErr, context.Canceled) {
										execState = ai.ExecCanceled
									} else {
										execState = ai.ExecFailed
									}
								}
							}
						}
					}
				}

				// Unconditionally verify original liveRunHandle physical identity
				// immediately before publishing terminal Hub status so mid-delivery
				// or post-turn physical drift ALWAYS converges to ExecInterrupted
				// (never ExecCompleted or racing ExecCanceled).
				if checkLivePhysDrifted() || liveDriftDetected {
					execState = ai.ExecInterrupted
				}

				var wtMeta *delegationWorktreeMeta
				var touchedFiles []string
				if !isWritableLive && wtWorkdir != "" && execState != ai.ExecInterrupted {
					baseSHA := ""
					if cur := hub.Target(targetID); cur != nil {
						baseSHA = cur.EffectiveDiffBaseSHA()
					}
					wtMeta, touchedFiles = probeDelegationWorktreeMeta(wtWorkdir, baseSHA)
				}

				for attempt := 0; attempt < 3; attempt++ {
					cur := hub.Target(targetID)
					if cur == nil || cur.RunID != nextRunID {
						break
					}
					if cur.ExecState.IsTerminal() {
						if execState == ai.ExecInterrupted && cur.ExecState != ai.ExecInterrupted {
							// Physical directory drift takes strict precedence over any
							// racing terminal state for the same RunID.
						} else {
							break
						}
					}
					prevVer := cur.Version
					cur.ExecState = execState
					if wtMeta != nil {
						cur.TouchedFiles = append([]string(nil), touchedFiles...)
						if wtMeta.headSHA != "" {
							cur.HeadCommitSHA = wtMeta.headSHA
						}
						if wtMeta.changesDigest != "" {
							cur.ChangesDigest = wtMeta.changesDigest
						}
						cur.UncommittedCount = wtMeta.uncommittedCount
						cur.UntrackedCount = wtMeta.untrackedCount
						cur.UnmergedCommits = wtMeta.unmergedCommits
					}
					cur.Version = prevVer + 1
					cur.UpdatedAt = time.Now()
					if upErr := hub.UpsertTargetCASRun(cur, nextRunID, prevVer); upErr == nil || !errors.Is(upErr, ai.ErrVersionConflict) {
						break
					}
				}

				a.syncMu.Lock()
				latePending, latePendingMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
				lateEpochOK := parentSessEpoch == 0 || mgr.SessionEpoch(parentSessID) == parentSessEpoch
				if !lateEpochOK && len(latePending) > 0 {
					pendingIdentityInvalid = true
				}
				latePhysDrifted := checkLivePhysDrifted()
				if execState == ai.ExecCompleted && len(latePending) > 0 &&
					lateEpochOK && !latePhysDrifted &&
					watchCtx.Err() == nil && (liveHandle == nil || !liveHandle.isCancelRequested()) &&
					!a.winClosed.Load() && !mgr.IsClosed() && a.ai.mgrAtomic.Load() == mgr &&
					(!isWritableLive || slotDir == "" || hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID)) {
					a.syncMu.Unlock()
					if cur := hub.Target(targetID); cur != nil && cur.RunID == nextRunID {
						policyOK := true
						if policy, hasPolicy := mgr.LatestEffectivePolicy(parentSessID); hasPolicy && policy.Initialized {
							if policy.Deleted || policy.PendingRebind || policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan || policy.Approval == ai.ApprovalReadOnly ||
								sessionPolicyBindingDriftReason(parentSnap, policy, true) != "" {
								policyOK = false
							}
						}
						if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, cur, parentSessID, guard.effectiveDir, true); policyOK && ok {
							eligible, stale, resolvedBID, resolvedInst, resolvedModel, resolvedContextEpoch := resolveManagedLiveFollowUps(mgr, parentSessID, latePending, latePendingMeta, curBackendID)
							if len(stale) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
								addPendingReconfirmEntriesIdempotent(mgr, parentSessID, stale...)
								a.ai.sessionsDirty.Store(true)
							}
							if len(eligible) > 0 {
								updateTargetExecStateCASRun(hub, targetID, nextRunID, ai.ExecRunning)
								invalidateTargetVerificationCAS(hub, targetID)
								curBackendID = resolvedBID
								if firstMeta, ok := latePendingMeta[eligible[0].ID]; ok && firstMeta.origin.HasOrigin {
									promptOrigin = firstMeta.origin
									promptOrigin.Scope = firstMeta.origin.Scope.Clone()
								} else if curSnap, ok := mgr.SessionSnapshot(parentSessID); ok {
									promptOrigin = captureUnsentPromptOriginWithMgr(mgr, curSnap, cur)
									if parentSessEpoch != 0 {
										promptOrigin.SessionEpoch = parentSessEpoch
									}
								}
								curPrompt, curAttach := ai.MergeQueuedPrompts(eligible)
								runCtx := ai.WithExpectedContextEpoch(ai.WithExpectedBackendID(ai.WithExpectedModel(ai.WithExpectedBackendInst(watchCtx, resolvedInst), resolvedModel), resolvedBID), resolvedContextEpoch)
								beforeReconfirmMatches := countMatchingPendingEntries(mgr.PendingReconfirmEntries(parentSessID), curPrompt, curAttach)
								if !isWritableLive && wtWorkdir != "" {
									followErr = mgr.SendPromptInWorktreeWait(runCtx, parentSess, curBackendID, curPrompt, curAttach, wtWorkdir)
								} else {
									followErr = mgr.SendPromptWait(runCtx, parentSess, curBackendID, curPrompt, curAttach)
								}
								if followErr == nil {
									if checkLivePhysDrifted() {
										execState = ai.ExecInterrupted
									}
									continue
								}
								preBackendRejected := ai.IsPreBackendRejection(followErr)
								reason, uiPreBackend := isPreBackendRejectError(followErr)
								if !preBackendRejected {
									reason = ""
									uiPreBackend = false
								}
								followPreBackendRejected = preBackendRejected
								if preBackendRejected {
									followRejectReason = reason
									if isWorktreeIdentityReason(reason) {
										pendingIdentityInvalid = true
									}
									if strings.TrimSpace(curPrompt) != "" || len(curAttach) > 0 {
										if countMatchingPendingEntries(mgr.PendingReconfirmEntries(parentSessID), curPrompt, curAttach) <= beforeReconfirmMatches {
											if errors.Is(followErr, ai.ErrSessionPolicyDrift) && !a.winClosed.Load() && !mgr.IsClosed() {
												addPendingReconfirmEntriesIdempotent(mgr, parentSessID, eligible...)
												a.ai.sessionsDirty.Store(true)
											} else {
												cancelledPending = append(cancelledPending, eligible...)
											}
										}
									}
								}
								if errors.Is(followErr, ai.ErrWorktreeUnavailable) {
									pendingIdentityInvalid = true
								}
								if errors.Is(followErr, ai.ErrTurnStillStopping) {
									if !checkLivePhysDrifted() {
										updateTargetExecStateCASRun(hub, targetID, nextRunID, ai.ExecStopping)
									}
									<-mgr.SessionExitChan(parentSessID)
									if checkLivePhysDrifted() || liveDriftDetected {
										execState = ai.ExecInterrupted
									} else {
										execState = ai.ExecCanceled
									}
								} else {
									<-mgr.SessionExitChan(parentSessID)
									if checkLivePhysDrifted() || liveDriftDetected {
										execState = ai.ExecInterrupted
									} else if preBackendRejected {
										if errors.Is(followErr, context.Canceled) && !uiPreBackend {
											execState = ai.ExecCanceled
										} else {
											execState = ai.ExecInterrupted
										}
									} else if errors.Is(followErr, context.Canceled) {
										execState = ai.ExecCanceled
									} else {
										execState = ai.ExecFailed
									}
								}
								continue
							}
							latePending = nil
							latePendingMeta = nil
						} else if !ok && isWorktreeIdentityReason(reason) {
							pendingIdentityInvalid = true
						}
					}
					a.syncMu.Lock()
				}
				if latePhysDrifted && execState != ai.ExecInterrupted {
					execState = ai.ExecInterrupted
					a.syncMu.Unlock()
					for attempt := 0; attempt < 3; attempt++ {
						cur := hub.Target(targetID)
						if cur == nil || cur.RunID != nextRunID || cur.ExecState == ai.ExecInterrupted {
							break
						}
						prevVer := cur.Version
						cur.ExecState = ai.ExecInterrupted
						cur.Version = prevVer + 1
						cur.UpdatedAt = time.Now()
						if upErr := hub.UpsertTargetCASRun(cur, nextRunID, prevVer); upErr == nil || !errors.Is(upErr, ai.ErrVersionConflict) {
							break
						}
					}
					a.syncMu.Lock()
				}
				if liveHandle != nil {
					liveHandle.finish()
				}
				if acquiredLiveLock {
					nextEntry, hasNext = hub.Scheduler().CompleteRunAndTakeNext(slotDir, targetID, nextRunID)
				}
				delete(a.ai.liveLaunching, targetID)
				delete(a.ai.liveDeliveryActive, targetID)
				a.syncMu.Unlock()
				if len(latePending) > 0 {
					eligLate, staleLate, _, _, _, _ := resolveManagedLiveFollowUps(mgr, parentSessID, latePending, latePendingMeta, curBackendID)
					if len(staleLate) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
						addPendingReconfirmEntriesIdempotent(mgr, parentSessID, staleLate...)
						a.ai.sessionsDirty.Store(true)
					}
					if len(eligLate) > 0 {
						cancelledPending = append(cancelledPending, eligLate...)
					}
				}
				break
			}
			if hasNext && nextEntry != nil {
				dispatchWokenLiveWriteEntry(hub, a, slotDir, nextEntry)
			}
			a.winMu.RLock()
			hasUIPump := a.win != nil || a.testPostUIHook != nil
			a.winMu.RUnlock()
			if !hasUIPump {
				a.ai.sessionsDirty.Store(true)
				if len(cancelledPending) > 0 && !a.winClosed.Load() {
					addPendingReconfirmEntriesIdempotent(mgr, parentSessID, cancelledPending...)
				}
			} else {
				a.postUI(func() {
					a.ai.sessionsDirty.Store(true)
					if a.ai.mgrAtomic.Load() != mgr {
						if len(cancelledPending) > 0 {
							a.recoverUnsentPromptForSessionWithOrigin(mgr, parentSessID, targetID, nextRunID, promptOrigin, cancelledPending, pendingIdentityInvalid)
						}
						return
					}
					if followErr != nil && !errors.Is(followErr, context.Canceled) && !a.winClosed.Load() {
						title := a.tr("AI 发送失败", "AI Send Failed")
						msg := followErr.Error()
						if followRejectReason != "" {
							msg = a.launchIneligibleMessage(followRejectReason)
						} else if !followPreBackendRejected && (errors.Is(followErr, ai.ErrSessionReplaced) || errors.Is(followErr, ai.ErrSessionVersionConflict)) {
							title = a.tr("执行已完成但会话未保存", "Turn Ran, Session Not Saved")
							if errors.Is(followErr, ai.ErrSessionReplaced) {
								msg = a.tr("当前回合已执行，但会话已在其他窗口被删除或替换，无法保存本次对话记录。", "The turn already executed, but this session was deleted or replaced in another window and could not be saved.")
							} else {
								msg = a.tr("当前回合已执行，但会话在其他窗口发生了冲突更改，无法保存本次对话记录。", "The turn already executed, but this session changed concurrently in another window and could not be saved.")
							}
							a.statusMsg = msg
						}
						a.notifyToast(title, msg, "error")
					}
					if len(cancelledPending) > 0 {
						a.recoverUnsentPromptForSessionWithOrigin(mgr, parentSessID, targetID, nextRunID, promptOrigin, cancelledPending, pendingIdentityInvalid)
					}
				})
			}
		}()
	}

	return true
}

// sanitizeRestoredVerification ensures rollback never restores a dead
// VerifyVerifying / ActiveVerifyOpID whose worker was already canceled or
// exited during tentative RunID rotation. Completed valid snapshots remain
// untouched; dead in-flight verifications transition to VerifyStale with an
// empty ActiveVerifyOpID so ai.CanVerify becomes true again.
func sanitizeRestoredVerification(targetID string, spec *ai.TargetSpec) {
	if spec == nil {
		return
	}
	if spec.VerifyState == ai.VerifyVerifying || strings.TrimSpace(spec.ActiveVerifyOpID) != "" {
		if !isLiveVerifyOpAlive(targetID, spec.ActiveVerifyOpID) {
			spec.VerifyState = ai.VerifyStale
			spec.ActiveVerifyOpID = ""
			spec.LastVerifySnapshot = nil
			spec.BaseIntegrated = nil
		}
	}
}

// rollbackManagedTargetRun performs scoped, non-clobbering rollback of a
// tentative parent RunID rotation after delivery rejection or send failure:
//   - Fast path (cur.Version == rotatedVer): zero concurrent mutations occurred,
//     so prevSpecSnapshot is restored verbatim at rotatedVer+1 (sanitizing any
//     dead VerifyVerifying/ActiveVerifyOpID whose worker already exited).
//   - Concurrent-mutation path (cur.Version > rotatedVer): starts from cur.Clone()
//     so concurrent updates (Availability, CleanupState, LandState, Permission,
//     VerifyCmd, ExecInterrupted, etc.) are preserved intact, selectively undoing
//     only tentative launch fields and sanitizing any dead VerifyVerifying state.
func rollbackManagedTargetRun(hub *ai.Hub, targetID, nextRunID string, rotatedVer int64, prevSpecSnapshot *ai.TargetSpec) {
	if hub == nil || strings.TrimSpace(targetID) == "" || prevSpecSnapshot == nil {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		cur := hub.Target(targetID)
		if cur == nil || cur.RunID != nextRunID {
			return
		}
		if cur.Version == rotatedVer {
			restored := prevSpecSnapshot.Clone()
			sanitizeRestoredVerification(targetID, restored)
			restored.Version = rotatedVer + 1
			restored.UpdatedAt = time.Now()
			if err := hub.ReplaceTargetRun(restored, nextRunID, rotatedVer); err == nil {
				return
			} else if !errors.Is(err, ai.ErrVersionConflict) {
				return
			}
			continue
		}
		patched := cur.Clone()
		patched.RunID = prevSpecSnapshot.RunID
		wasTentativeActive := cur.ExecState == ai.ExecRunning || cur.ExecState == ai.ExecStarting
		if wasTentativeActive {
			patched.ExecState = prevSpecSnapshot.ExecState
		}
		if cur.VerifyCmd == prevSpecSnapshot.VerifyCmd &&
			cur.Availability == prevSpecSnapshot.Availability &&
			cur.CleanupState == prevSpecSnapshot.CleanupState &&
			cur.LandState == prevSpecSnapshot.LandState &&
			cur.Permission == prevSpecSnapshot.Permission &&
			wasTentativeActive &&
			cur.VerifyState == ai.VerifyStale {
			patched.VerifyState = prevSpecSnapshot.VerifyState
			patched.LastVerifySnapshot = prevSpecSnapshot.LastVerifySnapshot.Clone()
			if prevSpecSnapshot.BaseIntegrated != nil {
				v := *prevSpecSnapshot.BaseIntegrated
				patched.BaseIntegrated = &v
			} else {
				patched.BaseIntegrated = nil
			}
			patched.ActiveVerifyOpID = prevSpecSnapshot.ActiveVerifyOpID
		}
		sanitizeRestoredVerification(targetID, patched)
		patched.Version = cur.Version + 1
		patched.UpdatedAt = time.Now()
		if err := hub.ReplaceTargetRun(patched, nextRunID, cur.Version); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
			return
		}
	}
}

// aiDelegateModalView renders the calm Plan A "派给并行代理" modal dialog.
func (a *App) aiDelegateModalView(c *ui.Context, p theme.Palette) {
	if !a.ai.delegateModalOpen {
		return
	}
	parentRoot := a.sessionBoundRepoCanon(a.ai.mgr, a.delegationHub(), a.ai.activeID)
	if parentRoot == "" && a.eng != nil {
		parentRoot = a.eng.RootDir()
	}
	if a.ai.delegateRepo == "" {
		a.ai.delegateRepo = parentRoot
	}
	if a.ai.delegateMode == "" {
		a.ai.delegateMode = "readonly"
	}
	if a.ai.delegateProvider == "" {
		a.ai.delegateProvider = a.defaultDelegationProvider()
	}

	// Collect candidate repos: current workspace roots + recent workspaces.
	type repoOpt struct {
		path      string
		label     string
		isCurrent bool
	}
	var repos []repoOpt
	seenRepo := make(map[string]bool)
	addRepo := func(dir string, isCur bool) {
		clean := strings.TrimSpace(dir)
		if clean == "" {
			return
		}
		key := canonicalWorkspaceKey(clean)
		if key == "" || seenRepo[key] {
			return
		}
		seenRepo[key] = true
		repos = append(repos, repoOpt{
			path:      clean,
			label:     filepath.Base(clean),
			isCurrent: isCur,
		})
	}
	if a.eng != nil {
		addRepo(a.eng.RootDir(), true)
		for _, r := range a.eng.WorkspaceRoots() {
			addRepo(r.Dir, sameWorkspaceDir(r.Dir, parentRoot))
		}
	}
	for _, rec := range a.cfg.RecentWorkspaces {
		if len(repos) >= 5 {
			break
		}
		if info, err := os.Stat(rec); err == nil && info.IsDir() {
			addRepo(rec, sameWorkspaceDir(rec, parentRoot))
		}
	}
	if a.ai.delegateRepo != "" {
		addRepo(a.ai.delegateRepo, sameWorkspaceDir(a.ai.delegateRepo, parentRoot))
	}

	// Collect reusable child sessions belonging to the active parent session.
	type childOpt struct {
		id    string
		label string
	}
	var children []childOpt
	seenChild := make(map[string]bool)
	for _, rec := range a.delegationHub().Delegations().DelegationsForParent(a.ai.activeID) {
		if rec.ChildSessionID == "" || seenChild[rec.ChildSessionID] {
			continue
		}
		seenChild[rec.ChildSessionID] = true
		lbl := strings.TrimSpace(rec.Title)
		if lbl == "" {
			lbl = rec.ChildSessionID
		}
		children = append(children, childOpt{
			id:    rec.ChildSessionID,
			label: fmt.Sprintf("%s · %s", delegationProviderDisplay(rec.Provider), lbl),
		})
	}

	isWrite := a.ai.delegateMode == "worktree"
	isCrossRepo := parentRoot != "" && a.ai.delegateRepo != "" && !sameWorkspaceDir(a.ai.delegateRepo, parentRoot)
	autoWakeAllowed := !isWrite && !isCrossRepo
	if !autoWakeAllowed {
		a.ai.delegateAutoWake = false
	}

	wincDialog(c, p, &a.ai.delegateModalOpen, 520, 0, true, func() {
		ui.Column(c.Key("ai-delegate-modal")).FillWidth().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconSubagent, 14, p.AIViolet)
				ui.Text(c, a.tr("派给并行代理", "Delegate to Parallel Agent")).FontSize(13).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine()
				if wincIconBtn(c, p, "ai-dlg-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.ai.delegateModalOpen = false
				}
			})

			ui.Column(c).FillWidth().Padding(14, 16, 16, 16).Gap(12).Children(func() {
				// 1. Task input
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Text(c, a.tr("任务内容", "Task")).FontSize(11).Bold().TextColor(p.TextMuted)
					ui.Box(c).FillWidth().Height(74).Radius(6).Background(p.GroupBg).
						BorderWidth(1).BorderColor(p.Border).Padding(6, 8).Children(func() {
						ui.TextArea(c.Key("ai-dlg-task-input"), &a.ai.delegateTaskInput).Fill().
							Background(ui.Transparent).BorderWidth(0).
							Label(a.tr("并行任务描述", "Delegated task description")).
							Placeholder(a.tr("描述要并行处理的任务，例如：审查模块并发安全、在独立 Worktree 修复测试…", "Describe the task for the parallel agent…"))
					})
				})

				// 2. Executor: New vs Reuse existing
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Text(c, a.tr("执行者", "Executor")).FontSize(11).Bold().TextColor(p.TextMuted)
					ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
						isReuse := a.ai.delegateReuseChildID != ""
						if delegationChoicePill(c, p, "ai-dlg-exec-new", a.tr("新建代理", "New agent"), !isReuse, false) {
							a.ai.delegateReuseChildID = ""
						}
						if delegationChoicePill(c, p, "ai-dlg-exec-reuse", a.tr("复用已有代理", "Reuse existing"), isReuse, len(children) == 0 && !isReuse) {
							if len(children) > 0 && a.ai.delegateReuseChildID == "" {
								a.ai.delegateReuseChildID = children[0].id
								a.ai.delegateBatchMode = false
								a.ai.delegateBatchProviders = nil
							}
						}
					})
					if a.ai.delegateReuseChildID != "" && len(children) > 0 {
						ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
							for _, ch := range children {
								item := ch
								if delegationChoicePill(c, p, "ai-dlg-child-"+item.id, item.label, a.ai.delegateReuseChildID == item.id, false) {
									a.ai.delegateReuseChildID = item.id
								}
							}
						})
					}
				})

				// 3. Provider: Codex / Claude / OpenAI (single or batch multi-provider group)
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					isReuse := a.ai.delegateReuseChildID != ""
					if isReuse {
						a.ai.delegateBatchMode = false
					}
					batchActive := a.ai.delegateBatchMode && !isReuse
					if batchActive && len(a.ai.delegateBatchProviders) == 0 {
						a.ai.delegateBatchProviders = map[string]bool{
							delegationProviderDisplay(a.ai.delegateProvider): true,
						}
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, a.tr("代理引擎", "Provider")).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0)
						if !isReuse {
							if delegationChoicePill(c, p, "ai-dlg-batch-toggle", a.tr("批量并行", "Batch parallel"), batchActive, false) {
								a.ai.delegateBatchMode = !a.ai.delegateBatchMode
								if a.ai.delegateBatchMode {
									if len(a.ai.delegateBatchProviders) == 0 {
										a.ai.delegateBatchProviders = map[string]bool{
											delegationProviderDisplay(a.ai.delegateProvider): true,
										}
									}
								} else if sel := a.selectedDelegationBatchProviders(); len(sel) > 0 {
									a.ai.delegateProvider = sel[0]
								}
							}
						}
					})
					ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
						for _, prov := range []string{"Codex", "Claude", "OpenAI"} {
							pv := prov
							active := strings.EqualFold(a.ai.delegateProvider, pv)
							if batchActive {
								active = a.ai.delegateBatchProviders[pv]
							}
							if delegationChoicePill(c, p, "ai-dlg-prov-"+pv, pv, active, false) {
								if batchActive {
									if a.ai.delegateBatchProviders == nil {
										a.ai.delegateBatchProviders = make(map[string]bool)
									}
									if a.ai.delegateBatchProviders[pv] {
										if len(a.selectedDelegationBatchProviders()) > 1 {
											delete(a.ai.delegateBatchProviders, pv)
										}
									} else {
										a.ai.delegateBatchProviders[pv] = true
									}
									if sel := a.selectedDelegationBatchProviders(); len(sel) > 0 {
										a.ai.delegateProvider = sel[0]
									}
								} else {
									a.ai.delegateProvider = pv
									a.ai.delegateBatchProviders = map[string]bool{pv: true}
								}
							}
						}
					})
					if batchActive {
						sel := a.selectedDelegationBatchProviders()
						if len(sel) >= 2 {
							ui.Textf(c, a.tr("并行派发 %d 个代理 · 齐集后一次汇总", "Dispatch %d agents in parallel · barrier summary once all finish"), len(sel)).
								FontSize(10.5).TextColor(p.AIViolet).FillWidth().Wrap()
						} else {
							ui.Text(c, a.tr("请选择 2–3 个代理以并行派发并统一汇总", "Select 2–3 providers to dispatch as a parallel barrier group")).
								FontSize(10.5).TextColor(p.TextDim).FillWidth().Wrap()
						}
					}
				})

				// 4. Target Repo
				if len(repos) > 0 {
					ui.Column(c).FillWidth().Gap(5).Children(func() {
						ui.Text(c, a.tr("目标仓库", "Target repo")).FontSize(11).Bold().TextColor(p.TextMuted)
						ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
							for idx, rp := range repos {
								opt := rp
								lbl := opt.label
								if opt.isCurrent {
									lbl += a.tr("（当前）", " (current)")
								}
								active := sameWorkspaceDir(a.ai.delegateRepo, opt.path)
								if delegationChoicePill(c, p, fmt.Sprintf("ai-dlg-repo-%d", idx), lbl, active, false) {
									a.ai.delegateRepo = opt.path
								}
							}
						})
					})
				}

				// 5. Mode: Read-only review vs Isolated Worktree
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Text(c, a.tr("执行模式", "Mode")).FontSize(11).Bold().TextColor(p.TextMuted)
					ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
						if delegationChoicePill(c, p, "ai-dlg-mode-ro", a.tr("只读审阅", "Read-only review"), a.ai.delegateMode != "worktree", false) {
							a.ai.delegateMode = "readonly"
						}
						if delegationChoicePill(c, p, "ai-dlg-mode-wt", a.tr("独立 Worktree", "Isolated Worktree"), a.ai.delegateMode == "worktree", false) {
							a.ai.delegateMode = "worktree"
							a.ai.delegateAutoWake = false
						}
					})
				})

				// 6. Auto-wake checkbox (auto-disabled for write / cross-repo with clear 1-line note)
				ui.Column(c.Key("ai-dlg-autowake-box")).FillWidth().Gap(4).Children(func() {
					chkRow := ui.Row(c.Key("ai-dlg-autowake-row")).FillWidth().Gap(7).AlignItems(ui.Center).
						Disabled(!autoWakeAllowed)
					if autoWakeAllowed {
						chkRow.Cursor(ui.CursorPointer)
					}
					var chkClicked bool
					chkRow.Children(func() {
						if wincMicroCheckbox(c, p, "ai-dlg-autowake-chk", a.ai.delegateAutoWake && autoWakeAllowed, a.tr("完成后自动唤醒父对话", "Auto-wake parent when finished")) && autoWakeAllowed {
							chkClicked = true
							a.ai.delegateAutoWake = !a.ai.delegateAutoWake
						}
						col := p.Text
						if !autoWakeAllowed {
							col = p.TextDim
						}
						ui.Text(c, a.tr("完成后自动唤醒父对话", "Auto-wake parent when finished")).FontSize(11.5).TextColor(col).SingleLine()
					})
					if chkRow.Clicked() && !chkClicked && autoWakeAllowed {
						a.ai.delegateAutoWake = !a.ai.delegateAutoWake
					}
					if !autoWakeAllowed {
						note := a.tr("跨仓库任务需手动确认回传，已自动关闭自动唤醒。", "Auto-wake is disabled for cross-repo tasks; results require manual confirmation.")
						if isCrossRepo && parentRoot != "" && a.ai.delegateRepo != "" {
							note = fmt.Sprintf(a.tr("父对话绑定仓库 (%s) 与目标仓库 (%s) 不同，需手动确认回传，已自动关闭自动唤醒。", "Parent session repo (%s) differs from target repo (%s); auto-wake disabled."), filepath.Base(parentRoot), filepath.Base(a.ai.delegateRepo))
						}
						if isWrite {
							note = a.tr("独立 Worktree 写入模式需手动确认回传，已自动关闭自动唤醒。", "Auto-wake is disabled for worktree write tasks; results require manual confirmation.")
						}
						ui.Text(c, note).FontSize(10.5).TextColor(p.TextDim).FillWidth().Wrap()
					}
				})

				if a.ai.delegateErr != "" {
					ui.Text(c, a.ai.delegateErr).FontSize(11).TextColor(p.Error).FillWidth().Wrap()
				}

				// Footer
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Padding(4, 0, 0, 0).Children(func() {
					ui.Box(c).Grow(1)
					if wincPillBtn(c, p, "ai-dlg-cancel", a.tr("取消", "Cancel"), false) {
						a.ai.delegateModalOpen = false
					}
					if wincPillBtn(c, p, "ai-dlg-submit", a.tr("派发任务", "Dispatch"), true) {
						a.submitAIDelegateModal()
					}
				})
			})
		})
	})
}

func delegationChoicePill(c *ui.Context, p theme.Palette, key, label string, active, disabled bool) bool {
	btn := ui.Row(c.Key(key)).Height(24).Padding(0, 9).Center().Radius(5).
		BorderWidth(1).Role(ui.RoleButton).Label(label).Disabled(disabled)
	if active {
		btn.Background(p.AIViolet.Alpha(0.16)).BorderColor(p.AIViolet.Alpha(0.55))
	} else {
		btn.Background(p.CardBg).BorderColor(p.Border)
	}
	if !disabled {
		btn.Cursor(ui.CursorPointer)
		if !active && btn.Hovered() {
			btn.Background(p.Hover)
		}
	}
	btn.Children(func() {
		col := p.TextMuted
		if disabled {
			col = p.TextDim
		} else if active {
			col = p.AIViolet
		}
		t := ui.Text(c, label).FontSize(11).TextColor(col).SingleLine().Ellipsis("…")
		if active {
			t.Bold()
		}
	})
	return !disabled && btn.Clicked()
}

func (a *App) resolveDelegationBackend(provider string) (string, ai.BackendKind, string, bool) {
	if a == nil || a.ai.mgr == nil {
		return "", "", "", false
	}
	want := strings.ToLower(strings.TrimSpace(provider))
	switch {
	case strings.Contains(want, "codex"):
		if b := a.ai.mgr.Backend("acp:codex-acp"); b != nil {
			return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
		}
		for _, b := range a.ai.mgr.Backends() {
			if strings.Contains(strings.ToLower(b.ID()+" "+b.Name()), "codex") {
				return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
			}
		}
		return "", "", "", false
	case strings.Contains(want, "claude"):
		if b := a.ai.mgr.Backend("claude_cli"); b != nil {
			return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
		}
		for _, b := range a.ai.mgr.Backends() {
			if b.Kind() == ai.BackendClaudeCLI || strings.Contains(strings.ToLower(b.ID()+" "+b.Name()), "claude") {
				return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
			}
		}
		return "", "", "", false
	case strings.Contains(want, "openai"):
		if b := a.ai.mgr.Backend("openai"); b != nil {
			return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
		}
		for _, b := range a.ai.mgr.Backends() {
			if b.Kind() == ai.BackendOpenAICompat {
				return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
			}
		}
		return "", "", "", false
	default:
		if want == "" {
			bID, _, model := a.defaultAIBackendAndModel()
			if b := a.ai.mgr.Backend(bID); b != nil {
				return b.ID(), b.Kind(), model, true
			}
			return "", "", "", false
		}
		if b := a.ai.mgr.Backend(strings.TrimSpace(provider)); b != nil {
			return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID()), true
		}
		return "", "", "", false
	}
}

func (a *App) prepareAndLaunchDelegatedChild(
	hub *ai.Hub,
	mgr *ai.Manager,
	eng *engine.Engine,
	rec *ai.DelegationRecord,
	parentSessID, parentCanon, targetRepo, repoCanon, repoName, provider, backendID string,
	backendKind ai.BackendKind,
	model string,
	forcedNew bool,
) *ai.TargetSpec {
	isWorktree := rec.Location == ai.LocationWorktree
	isReadOnly := rec.Permission == ai.PermReadOnly
	wantWritable := !isReadOnly
	if a == nil || a.winClosed.Load() || mgr == nil || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
		_ = hub.Delegations().MarkStaleHistory(rec.DelegationID, "window_or_manager_inactive")
		return nil
	}
	if wantWritable && hub.EffectiveReviewAccess(targetRepo, a.windowID()) != ai.AccessManage {
		_ = hub.Delegations().MarkStaleHistory(rec.DelegationID, "window_ownership_lost")
		msg := a.tr("目标仓库已由其他窗口接管，只读预览不可派发写入型子代理任务。", "Target repository is managed by another window; writable delegation is disabled in read-only preview.")
		a.statusMsg = msg
		a.notifyToast(a.tr("只读预览模式", "Read-Only Preview"), msg, "warning")
		return nil
	}
	wantMode := ai.ModeAsk
	wantApproval := ai.ApprovalReadOnly
	if !isReadOnly {
		wantMode = ai.ModeAgent
		wantApproval = ai.ApprovalReview
	}

	var childSess *ai.Session
	if !forcedNew {
		if rt := mgr.GetRuntime(targetRepo, rec.ChildSessionID); rt != nil && rt.Session != nil {
			if snap, isRunning, _, ok := mgr.SnapshotSession(rec.ChildSessionID); ok &&
				!isRunning &&
				snap.Mode == wantMode &&
				snap.Approval == wantApproval &&
				snap.ForceReadOnly == isReadOnly &&
				(snap.BackendID == "" || snap.BackendID == backendID) &&
				(snap.WorkspaceRoot == "" || sameWorkspaceDir(snap.WorkspaceRoot, targetRepo)) {
				childSess = rt.Session
			}
		}
	}
	if childSess == nil {
		childSess = ai.NewDraftSession(targetRepo, backendID, backendKind, model, wantMode, wantApproval)
		childSess.ID = rec.ChildSessionID
		childSess.Title = rec.Title
		childSess.TargetID = rec.ChildTargetID
		childSess.ForceReadOnly = isReadOnly
		if isWorktree {
			childSess.BoundIsWorktree = true
			childSess.BoundWorkdir = ""
			childSess.BoundWorktreeGitDir = ""
			childSess.BoundWorktreeInstanceID = ""
			childSess.BoundWorktreeBranch = ""
			childSess.BoundWorktreeDetached = false
			childSess.BoundRepoRoot = repoCanon
		} else if targetRepo != "" && parentCanon != "" && canonicalWorkspaceKey(targetRepo) != parentCanon {
			childSess.BoundWorkdir = filepath.Clean(targetRepo)
			childSess.BoundRepoRoot = repoCanon
		}
		mgr.PutSession(childSess)
	} else {
		mgr.UpdateSession(childSess.ID, func(s *ai.Session) {
			s.TargetID = rec.ChildTargetID
			if isReadOnly {
				s.ForceReadOnly = true
			}
			if isWorktree {
				s.BoundIsWorktree = true
				s.BoundWorkdir = ""
				s.BoundWorktreeGitDir = ""
				s.BoundWorktreeInstanceID = ""
				s.BoundWorktreeBranch = ""
				s.BoundWorktreeDetached = false
				s.BoundRepoRoot = repoCanon
			}
		})
	}

	now := time.Now()
	initWorkdir := targetRepo
	initExecState := ai.ExecRunning
	if isWorktree {
		// Safe A2 preparation phase: NEVER expose targetRepo as Workdir while ExecRunning
		// before the isolated worktree is created and identity-verified!
		initWorkdir = ""
		initExecState = ai.ExecStarting
	}
	childRunID := strings.TrimSpace(rec.ChildRunID)
	if childRunID == "" {
		childRunID = ai.NewRunID()
	}
	spec := &ai.TargetSpec{
		TargetID:        rec.ChildTargetID,
		RunID:           childRunID,
		Version:         1,
		SessionID:       rec.ChildSessionID,
		RepoCanonicalID: repoCanon,
		RepoName:        repoName,
		Workdir:         initWorkdir,
		Title:           rec.Title,
		Provider:        provider,
		Location:        rec.Location,
		Permission:      rec.Permission,
		ExecState:       initExecState,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		DelegatedBy:     parentSessID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		_ = hub.Delegations().MarkStaleHistory(rec.DelegationID, "child_target_register_failed")
		a.statusMsg = err.Error()
		a.notifyToast(a.tr("无法登记子代理目标", "Could Not Register Child Target"), err.Error(), "error")
		return nil
	}
	a.ai.sessionsDirty.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	a.registerDelegateCancel(rec.DelegationID, rec.ChildSessionID, cancel)
	go a.runDelegatedAgentBackground(ctx, cancel, hub, mgr, eng, rec, spec, childSess, backendID, rec.Prompt, targetRepo, parentCanon, isWorktree)
	return spec
}

func (a *App) submitAIDelegateModal() {
	prompt := strings.TrimSpace(a.ai.delegateTaskInput)
	if prompt == "" {
		a.ai.delegateErr = a.tr("请填写要派发给并行代理的任务内容。", "Please enter a task prompt.")
		return
	}
	if a.winClosed.Load() || a.ai.mgr == nil || a.ai.mgr.IsClosed() || a.ai.mgrAtomic.Load() != a.ai.mgr {
		a.ai.delegateErr = a.tr("AI 服务未就绪或窗口已关闭。", "AI manager is not initialized or window is closing.")
		return
	}
	parentSess := a.ensureActiveAISession()
	if parentSess == nil {
		a.ai.delegateErr = a.tr("当前没有可用的父对话。", "No active parent session available.")
		return
	}

	hub := a.delegationHub()
	mgr := a.ai.mgr
	parentCanon := a.sessionBoundRepoCanon(mgr, hub, parentSess.ID)
	parentRoot := parentCanon
	if parentRoot == "" && a.eng != nil {
		parentRoot = a.eng.RootDir()
	}
	targetRepo := strings.TrimSpace(a.ai.delegateRepo)
	if targetRepo == "" {
		targetRepo = parentRoot
	}
	if targetRepo != "" {
		if info, statErr := os.Stat(targetRepo); statErr != nil || !info.IsDir() {
			a.ai.delegateErr = a.tr("目标仓库目录已不存在，无法派发并行代理。", "Target repository directory does not exist.")
			return
		}
	}

	repoCanon := canonicalWorkspaceKey(targetRepo)
	repoName := filepath.Base(targetRepo)

	isWorktree := a.ai.delegateMode == "worktree"
	loc := ai.LocationLive
	perm := ai.PermReadOnly
	wantMode := ai.ModeAsk
	wantApproval := ai.ApprovalReadOnly
	if isWorktree {
		loc = ai.LocationWorktree
		perm = ai.PermRequireApproval
		wantMode = ai.ModeAgent
		wantApproval = ai.ApprovalReview
	}

	if perm != ai.PermReadOnly && hub.EffectiveReviewAccess(targetRepo, a.windowID()) != ai.AccessManage {
		a.ai.delegateErr = a.tr("目标仓库已由其他窗口接管，只读预览不可派发写入型 Worktree 任务。", "Target repository is managed by another window; write worktree delegation is disabled in read-only preview.")
		return
	}

	autoWake := a.ai.delegateAutoWake && !isWorktree && repoCanon != "" && repoCanon == parentCanon
	title := ai.DeriveTitleFromPrompt(prompt)
	parentTargetID := a.currentTargetIDForSessionWithMgrHub(mgr, hub, parentSess.ID)
	parentRunID := a.currentTargetRunIDForSessionWithMgrHub(mgr, hub, parentSess.ID)
	stopEpoch := a.parentStopEpoch(parentSess.ID)
	reuseChildID := strings.TrimSpace(a.ai.delegateReuseChildID)

	// P1-3: Real batch multi-provider delegation from the modal when >=2 providers are selected.
	if a.ai.delegateBatchMode && reuseChildID == "" {
		batchProviders := a.selectedDelegationBatchProviders()
		if len(batchProviders) >= 2 {
			for _, pv := range batchProviders {
				if _, _, _, ok := a.resolveDelegationBackend(pv); !ok {
					a.ai.delegateErr = fmt.Sprintf(a.tr("未找到可用的 %s 后端，请在设置中配置或取消选择该代理。", "Backend %s is unavailable; configure it in Settings or deselect it."), pv)
					return
				}
			}
			groupID := fmt.Sprintf("grp-%d", time.Now().UnixNano())
			parentDelEpoch := mgr.SessionDeleteEpoch(parentSess.ID)
			reqs := make([]ai.DelegationDispatchRequest, 0, len(batchProviders))
			for _, pv := range batchProviders {
				reqs = append(reqs, ai.DelegationDispatchRequest{
					GroupID:           groupID,
					GroupTitle:        title,
					GroupSize:         len(batchProviders),
					ParentSessionID:   parentSess.ID,
					ParentDeleteEpoch: parentDelEpoch,
					ParentTargetID:    parentTargetID,
					ParentRunID:       parentRunID,
					ReplyToSessionID:  parentSess.ID,
					ReplyToTargetID:   parentTargetID,
					ParentStopEpoch:   stopEpoch,
					ChildTargetID:     ai.NewTargetID(),
					ChildRunID:        ai.NewRunID(),
					Provider:          pv,
					RepoCanonicalID:   repoCanon,
					RepoName:          repoName,
					Location:          loc,
					Permission:        perm,
					Title:             title,
					Prompt:            prompt,
					AutoWake:          autoWake,
				})
			}
			if _, err := a.dispatchDelegationGroup(reqs); err != nil {
				switch {
				case errors.Is(err, ai.ErrMaxParallelDelegations):
					a.ai.delegateErr = a.tr("当前对话已达并行代理上限（最多 3 个同时运行）。", "Maximum 3 concurrent parallel delegations per conversation.")
				case errors.Is(err, ai.ErrDelegationDepthExceeded):
					a.ai.delegateErr = a.tr("子代理不允许再嵌套派发新代理。", "Nested delegation from a child agent is not allowed.")
				case errors.Is(err, ai.ErrDelegationCycle):
					a.ai.delegateErr = a.tr("检测到循环派发关系，已阻止。", "Delegation cycle detected.")
				default:
					a.ai.delegateErr = err.Error()
				}
				return
			}
			a.ai.delegateModalOpen = false
			a.ai.delegateTaskInput = ""
			a.ai.delegateReuseChildID = ""
			a.ai.delegateBatchMode = false
			a.ai.delegateBatchProviders = nil
			a.ai.delegateErr = ""
			return
		}
	}

	provider := delegationProviderDisplay(a.ai.delegateProvider)
	backendID, backendKind, model, backendOK := a.resolveDelegationBackend(provider)
	if !backendOK {
		a.ai.delegateErr = fmt.Sprintf(a.tr("未找到可用的 %s 后端，请在设置中配置或显式选择其他代理。", "Backend %s is unavailable; configure it in Settings or choose another agent."), provider)
		return
	}

	// Enforce strict compatibility on any existing runtime session before reusing it
	// (prevents reusing a writable ModeAgent/ApprovalReview session as read-only even if untracked in DelegationService).
	forcedNewFromRuntime := false
	if reuseChildID != "" && reuseChildID != parentSess.ID && len(hub.Delegations().DelegationsForParent(reuseChildID)) == 0 {
		if snap, isRunning, _, ok := mgr.SnapshotSession(reuseChildID); ok {
			compat := !isRunning &&
				snap.Mode == wantMode &&
				snap.Approval == wantApproval &&
				snap.ForceReadOnly == (perm == ai.PermReadOnly) &&
				(snap.BackendID == "" || snap.BackendID == backendID) &&
				(snap.WorkspaceRoot == "" || sameWorkspaceDir(snap.WorkspaceRoot, targetRepo))
			if !compat {
				reuseChildID = ""
				forcedNewFromRuntime = true
			}
		}
	}

	childTargetID := ai.NewTargetID()
	childRunID := ai.NewRunID()

	rec, forcedNew, err := hub.Delegations().Dispatch(ai.DelegationDispatchRequest{
		ParentSessionID:     parentSess.ID,
		ParentDeleteEpoch:   mgr.SessionDeleteEpoch(parentSess.ID),
		ParentTargetID:      parentTargetID,
		ParentRunID:         parentRunID,
		ReplyToSessionID:    parentSess.ID,
		ReplyToTargetID:     parentTargetID,
		ParentStopEpoch:     stopEpoch,
		ChildTargetID:       childTargetID,
		ChildRunID:          childRunID,
		ReuseChildSessionID: reuseChildID,
		Provider:            provider,
		RepoCanonicalID:     repoCanon,
		RepoName:            repoName,
		Location:            loc,
		Permission:          perm,
		Title:               title,
		Prompt:              prompt,
		AutoWake:            autoWake,
	})
	if err != nil {
		switch {
		case errors.Is(err, ai.ErrMaxParallelDelegations):
			a.ai.delegateErr = a.tr("当前对话已达并行代理上限（最多 3 个同时运行）。", "Maximum 3 concurrent parallel delegations per conversation.")
		case errors.Is(err, ai.ErrDelegationDepthExceeded):
			a.ai.delegateErr = a.tr("子代理不允许再嵌套派发新代理。", "Nested delegation from a child agent is not allowed.")
		case errors.Is(err, ai.ErrDelegationCycle):
			a.ai.delegateErr = a.tr("检测到循环派发关系，已阻止。", "Delegation cycle detected.")
		default:
			a.ai.delegateErr = err.Error()
		}
		return
	}
	if forcedNewFromRuntime {
		forcedNew = true
	}

	a.ai.delegateModalOpen = false
	a.ai.delegateTaskInput = ""
	a.ai.delegateReuseChildID = ""
	a.ai.delegateBatchMode = false
	a.ai.delegateBatchProviders = nil
	a.ai.delegateErr = ""

	if forcedNew {
		a.notifyToast(
			a.tr("已创建新子代理会话", "Started Fresh Child Session"),
			a.tr("由于目标仓库或权限发生变化，已自动创建新的隔离会话。", "Created a fresh child session because target repo or permissions changed."),
			"info",
		)
	}

	a.prepareAndLaunchDelegatedChild(hub, mgr, a.eng, rec, parentSess.ID, parentCanon, targetRepo, repoCanon, repoName, provider, backendID, backendKind, model, forcedNew)
}

// dispatchDelegationGroup atomically dispatches a closed group of parallel
// delegated agents via DelegationService.DispatchGroup and launches each child
// worker with cancelable contexts and safe worktree/read-only contracts.
func (a *App) dispatchDelegationGroup(reqs []ai.DelegationDispatchRequest) ([]*ai.DelegationRecord, error) {
	if a == nil || a.winClosed.Load() || a.ai.mgr == nil || a.ai.mgr.IsClosed() || a.ai.mgrAtomic.Load() != a.ai.mgr {
		return nil, errors.New("ai manager is not initialized")
	}
	if len(reqs) == 0 {
		return nil, ai.ErrInvalidDelegationRequest
	}
	hub := a.delegationHub()
	mgr := a.ai.mgr
	eng := a.eng

	defaultGroupID := strings.TrimSpace(reqs[0].GroupID)
	if defaultGroupID == "" {
		defaultGroupID = fmt.Sprintf("grp-%d", time.Now().UnixNano())
	}
	parentSessID := strings.TrimSpace(reqs[0].ParentSessionID)
	if parentSessID == "" {
		if parentSess := a.ensureActiveAISession(); parentSess != nil {
			parentSessID = parentSess.ID
		}
	}
	if parentSessID == "" {
		return nil, ai.ErrInvalidDelegationRequest
	}

	parentCanon := a.sessionBoundRepoCanon(mgr, hub, parentSessID)
	parentTargetID := a.currentTargetIDForSessionWithMgrHub(mgr, hub, parentSessID)
	parentRunID := a.currentTargetRunIDForSessionWithMgrHub(mgr, hub, parentSessID)
	stopEpoch := a.parentStopEpoch(parentSessID)

	type resolvedChild struct {
		targetRepo  string
		repoCanon   string
		repoName    string
		provider    string
		backendID   string
		backendKind ai.BackendKind
		model       string
	}

	prepared := make([]ai.DelegationDispatchRequest, len(reqs))
	resolved := make([]resolvedChild, len(reqs))
	for i, req := range reqs {
		r := req
		if strings.TrimSpace(r.GroupID) == "" {
			r.GroupID = defaultGroupID
		}
		if strings.TrimSpace(r.ParentSessionID) == "" {
			r.ParentSessionID = parentSessID
		}
		if r.ParentDeleteEpoch == 0 && mgr != nil {
			r.ParentDeleteEpoch = mgr.SessionDeleteEpoch(r.ParentSessionID)
		}
		if strings.TrimSpace(r.ReplyToSessionID) == "" {
			r.ReplyToSessionID = r.ParentSessionID
		}
		if strings.TrimSpace(r.ParentTargetID) == "" {
			r.ParentTargetID = parentTargetID
		}
		if strings.TrimSpace(r.ParentRunID) == "" {
			r.ParentRunID = parentRunID
		}
		if strings.TrimSpace(r.ReplyToTargetID) == "" {
			r.ReplyToTargetID = parentTargetID
		}
		if r.ParentStopEpoch == 0 {
			r.ParentStopEpoch = stopEpoch
		}
		if strings.TrimSpace(r.ChildTargetID) == "" {
			r.ChildTargetID = ai.NewTargetID()
		}
		if strings.TrimSpace(r.ChildRunID) == "" {
			r.ChildRunID = ai.NewRunID()
		}
		if r.Location == "" {
			r.Location = ai.LocationLive
		}
		if r.Permission == "" {
			if r.Location == ai.LocationWorktree {
				r.Permission = ai.PermRequireApproval
			} else {
				r.Permission = ai.PermReadOnly
			}
		}
		targetRepo := strings.TrimSpace(r.RepoCanonicalID)
		if targetRepo == "" {
			targetRepo = parentCanon
		}
		if targetRepo == "" && eng != nil {
			targetRepo = eng.RootDir()
		}
		if targetRepo != "" {
			if info, statErr := os.Stat(targetRepo); statErr != nil || !info.IsDir() {
				return nil, fmt.Errorf("target repository directory does not exist: %s", targetRepo)
			}
		}
		repoCanon := canonicalWorkspaceKey(targetRepo)
		repoName := strings.TrimSpace(r.RepoName)
		if repoName == "" && targetRepo != "" {
			repoName = filepath.Base(targetRepo)
		}
		if r.Permission != ai.PermReadOnly && hub.EffectiveReviewAccess(targetRepo, a.windowID()) != ai.AccessManage {
			return nil, fmt.Errorf("target repository %s is managed by another window", repoName)
		}
		provider := delegationProviderDisplay(r.Provider)
		if strings.TrimSpace(r.Provider) == "" {
			provider = a.defaultDelegationProvider()
		}
		backendID, backendKind, model, backendOK := a.resolveDelegationBackend(provider)
		if !backendOK {
			return nil, fmt.Errorf("backend %s is unavailable", provider)
		}
		if strings.TrimSpace(r.Title) == "" {
			r.Title = ai.DeriveTitleFromPrompt(r.Prompt)
		}
		r.Provider = provider
		r.RepoCanonicalID = repoCanon
		r.RepoName = repoName
		r.GroupSize = len(reqs)
		r.AutoWake = r.AutoWake && r.Location != ai.LocationWorktree && r.Permission == ai.PermReadOnly && repoCanon != "" && repoCanon == parentCanon

		prepared[i] = r
		resolved[i] = resolvedChild{
			targetRepo:  targetRepo,
			repoCanon:   repoCanon,
			repoName:    repoName,
			provider:    provider,
			backendID:   backendID,
			backendKind: backendKind,
			model:       model,
		}
	}

	recs, err := hub.Delegations().DispatchGroup(prepared)
	if err != nil {
		return nil, err
	}
	for i, rec := range recs {
		rc := resolved[i]
		a.prepareAndLaunchDelegatedChild(hub, mgr, eng, rec, rec.ParentSessionID, parentCanon, rc.targetRepo, rc.repoCanon, rc.repoName, rc.provider, rc.backendID, rc.backendKind, rc.model, !rec.Reused)
	}
	return recs, nil
}

type delegationWorktreeMeta struct {
	baseSHA          string
	headSHA          string
	changesDigest    string
	uncommittedCount int
	untrackedCount   int
	unmergedCommits  int
	availability     ai.TargetAvailability
}

func probeDelegationWorktreeMeta(workdir, baseSHA string) (*delegationWorktreeMeta, []string) {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		return nil, nil
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer probeCancel()
	wtRepo := git.NewRepo(wd)
	finalSt := wtRepo.Status(probeCtx)
	if !finalSt.IsRepo {
		return nil, nil
	}
	ahead := 0
	if strings.TrimSpace(baseSHA) != "" {
		if aCount, _, ok := wtRepo.HeadRelation(probeCtx, baseSHA); ok {
			ahead = aCount
		}
	}
	changedFiles := collectDelegationStatusRelPaths(finalSt)
	return &delegationWorktreeMeta{
		baseSHA:          baseSHA,
		headSHA:          finalSt.HeadSHA,
		changesDigest:    computeDelegationChangesDigest(probeCtx, wd, wtRepo, finalSt),
		uncommittedCount: len(finalSt.Staged) + countDelegationTrackedUnstaged(finalSt.Unstaged),
		untrackedCount:   countDelegationUntracked(finalSt.Unstaged),
		unmergedCommits:  ahead,
		availability:     ai.AvailAvailable,
	}, changedFiles
}

func collectDelegationStatusRelPaths(st git.StatusSnapshot) []string {
	seen := map[string]bool{}
	var out []string
	add := func(list []git.FileStatus) {
		for _, f := range list {
			p := filepath.ToSlash(strings.TrimSpace(f.RelPath))
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	add(st.Conflicts)
	add(st.Staged)
	add(st.Unstaged)
	sort.Strings(out)
	return out
}

func countDelegationTrackedUnstaged(list []git.FileStatus) int {
	n := 0
	for _, f := range list {
		if f.Code != "?" && f.Code != "U" {
			n++
		}
	}
	return n
}

func countDelegationUntracked(list []git.FileStatus) int {
	n := 0
	for _, f := range list {
		if f.Code == "?" || f.Code == "U" {
			n++
		}
	}
	return n
}

// computeDelegationChangesDigest computes a content-based SHA-256 digest over
// HEAD, branch, staged index (`git diff --cached` + index blobs), unstaged
// tracked files, conflicts, and untracked file bytes so staged-only or in-place
// edits always change ChangesDigest.
func computeDelegationChangesDigest(ctx context.Context, dir string, repo *git.Repo, st git.StatusSnapshot) string {
	h := sha256.New()
	fmt.Fprintf(h, "HEAD:%s\nBRANCH:%s\nISREPO:%v\n", st.HeadSHA, st.Branch, st.IsRepo)
	if !st.IsRepo {
		return hex.EncodeToString(h.Sum(nil))
	}
	if repo == nil && strings.TrimSpace(dir) != "" {
		repo = git.NewRepo(dir)
	}
	if repo != nil {
		if cachedDiff, err := repo.RawDiff(ctx, true); err == nil {
			fmt.Fprintf(h, "CACHED_DIFF:%d\n%s\n", len(cachedDiff), cachedDiff)
		}
	}
	sortStatus := func(in []git.FileStatus) []git.FileStatus {
		cp := append([]git.FileStatus(nil), in...)
		sort.Slice(cp, func(i, j int) bool {
			if cp[i].RelPath != cp[j].RelPath {
				return cp[i].RelPath < cp[j].RelPath
			}
			return cp[i].Code < cp[j].Code
		})
		return cp
	}
	const maxFileBytes = 64 << 20
	hashFile := func(relPath string) {
		if strings.TrimSpace(dir) == "" {
			return
		}
		cleanRel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
		fullPath := filepath.Join(dir, filepath.FromSlash(cleanRel))
		info, err := os.Lstat(fullPath)
		if err != nil {
			fmt.Fprintf(h, "|FILE:%s:ABSENT\n", cleanRel)
			return
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(fullPath)
			fmt.Fprintf(h, "|SYMLINK:%s->%s\n", cleanRel, target)
			return
		}
		if info.IsDir() {
			fmt.Fprintf(h, "|DIR:%s\n", cleanRel)
			var sub []string
			_ = filepath.WalkDir(fullPath, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if d.IsDir() {
					if d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				if r, rErr := filepath.Rel(dir, p); rErr == nil {
					sub = append(sub, filepath.ToSlash(r))
				}
				if len(sub) >= 2000 {
					return fs.SkipAll
				}
				return nil
			})
			sort.Strings(sub)
			for _, sf := range sub {
				sfFull := filepath.Join(dir, filepath.FromSlash(sf))
				if sfInfo, sfErr := os.Lstat(sfFull); sfErr == nil && !sfInfo.IsDir() {
					fmt.Fprintf(h, "|SUB:%s:SZ:%d:", sf, sfInfo.Size())
					if f, oErr := os.Open(sfFull); oErr == nil {
						_, _ = io.CopyN(h, f, maxFileBytes)
						_ = f.Close()
					}
					_, _ = io.WriteString(h, "\n")
				}
			}
			return
		}
		fmt.Fprintf(h, "|FILE:%s:SZ:%d:", cleanRel, info.Size())
		if f, oErr := os.Open(fullPath); oErr == nil {
			_, _ = io.CopyN(h, f, maxFileBytes)
			_ = f.Close()
		}
		_, _ = io.WriteString(h, "\n")
	}

	for _, f := range sortStatus(st.Conflicts) {
		fmt.Fprintf(h, "C:%s:%s\n", f.Code, f.RelPath)
		hashFile(f.RelPath)
	}
	for _, f := range sortStatus(st.Staged) {
		fmt.Fprintf(h, "S:%s:%s\n", f.Code, f.RelPath)
		if repo != nil {
			if idxContent, err := repo.ShowIndexFile(ctx, f.RelPath); err == nil {
				fmt.Fprintf(h, "IDX:%d:%s\n", len(idxContent), idxContent)
			}
		}
		hashFile(f.RelPath)
	}
	for _, f := range sortStatus(st.Unstaged) {
		fmt.Fprintf(h, "U:%s:%s\n", f.Code, f.RelPath)
		hashFile(f.RelPath)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *App) runDelegatedAgentBackground(
	ctx context.Context,
	cancel context.CancelFunc,
	hub *ai.Hub,
	mgr *ai.Manager,
	eng *engine.Engine,
	rec *ai.DelegationRecord,
	spec *ai.TargetSpec,
	childSess *ai.Session,
	backendID, prompt, targetRepo, parentCanon string,
	isWorktree bool,
) {
	defer func() {
		if cancel != nil {
			cancel()
		}
		a.clearDelegateCancel(rec.DelegationID)
	}()
	if ctx == nil {
		ctx = context.Background()
	}

	execWorkdir := ""
	baseSHA := ""
	gitDir := ""
	instID := ""
	branchName := ""
	wantWritable := rec.Permission != ai.PermReadOnly || sessionWantsWritable(mgr, childSess, spec)

	if isWorktree {
		preCreateAbort := ""
		switch {
		case ctx.Err() != nil || a.winClosed.Load() || mgr == nil || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr:
			preCreateAbort = "window_or_manager_inactive"
		case wantWritable && hub.EffectiveReviewAccess(targetRepo, a.windowID()) != ai.AccessManage:
			preCreateAbort = "window_ownership_lost"
		default:
			cur := hub.Target(spec.TargetID)
			switch {
			case cur == nil || cur.RunID != spec.RunID:
				preCreateAbort = "child_target_superseded_or_removed"
			case cur.ExecState.IsTerminal() || cur.ExecState == ai.ExecStopping || cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted:
				preCreateAbort = "child_target_canceled_or_terminal"
			case cur.Availability != "" && cur.Availability != ai.AvailAvailable:
				preCreateAbort = "target_unavailable"
			case cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone:
				preCreateAbort = "target_cleanup_active"
			case cur.LandState != "" && cur.LandState != ai.LandNone:
				preCreateAbort = "target_landed"
			case wantWritable && cur.Permission == ai.PermReadOnly:
				preCreateAbort = "target_read_only"
			}
		}
		if preCreateAbort != "" {
			a.abortDelegatedChildBeforeLaunch(hub, rec, spec, "", "", "", "", "", preCreateAbort)
			return
		}

		slug := strings.Trim(delegationSlugRe.ReplaceAllString(strings.ToLower(rec.Title), "-"), "-")
		if slug == "" {
			slug = "task"
		}
		if len(slug) > 24 {
			slug = slug[:24]
		}
		branchName = fmt.Sprintf("gode-agent-%s-%d", slug, time.Now().UnixNano()%1_000_000)
		wtDir := filepath.Join(filepath.Dir(targetRepo), fmt.Sprintf("%s-wt-%s", filepath.Base(targetRepo), branchName))
		createdWT, wtErr := git.NewRepo(targetRepo).CreateWorktreeWithOptions(ctx, git.CreateWorktreeOptions{
			DirPath: wtDir,
			Branch:  branchName,
		})
		if wtErr != nil || strings.TrimSpace(createdWT) == "" {
			errMsg := "创建独立 Worktree 失败"
			if wtErr != nil {
				errMsg = fmt.Sprintf("创建独立 Worktree 失败: %v", wtErr)
			}
			a.finishDelegatedAgent(hub, mgr, rec, spec, parentCanon, ai.ExecFailed, errMsg, nil, &delegationWorktreeMeta{
				availability: ai.AvailMissing,
			})
			return
		}
		execWorkdir = safeCleanWorkspacePath(createdWT)
		var actualBranch string
		var idErr error
		gitDir, instID, actualBranch, idErr = ai.StampWorktreeInstanceID(execWorkdir, targetRepo)
		if idErr != nil {
			a.finishDelegatedAgent(hub, mgr, rec, spec, parentCanon, ai.ExecFailed, fmt.Sprintf("工作树身份校验失败: %v", idErr), nil, &delegationWorktreeMeta{
				availability: ai.AvailIdentityMismatch,
			})
			return
		}
		if strings.TrimSpace(actualBranch) != "" {
			branchName = strings.TrimSpace(actualBranch)
		}

		wtRepo := git.NewRepo(execWorkdir)
		baseSt := wtRepo.Status(ctx)
		baseSHA = baseSt.HeadSHA
		initialDigest := computeDelegationChangesDigest(ctx, execWorkdir, wtRepo, baseSt)

		wtDetached := strings.TrimSpace(branchName) == ""
		mgr.UpdateSession(childSess.ID, func(s *ai.Session) {
			s.WorkspaceRoot = execWorkdir
			s.BoundWorkdir = execWorkdir
			s.BoundRepoRoot = rec.RepoCanonicalID
			s.BoundIsWorktree = true
			s.BoundWorktreeGitDir = gitDir
			s.BoundWorktreeInstanceID = instID
			s.BoundWorktreeBranch = branchName
			s.BoundWorktreeDetached = wtDetached
			s.TargetID = spec.TargetID
			s.ScopeRoot = execWorkdir
		})
		casOK := false
		casAbortReason := ""
		for attempt := 0; attempt < 3; attempt++ {
			if ctx.Err() != nil || a.winClosed.Load() || mgr == nil || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
				casAbortReason = "window_or_manager_inactive"
				break
			}
			latest := hub.Target(spec.TargetID)
			if latest == nil || latest.RunID != spec.RunID {
				casAbortReason = "child_target_superseded_or_removed"
				break
			}
			if latest.ExecState.IsTerminal() || latest.ExecState == ai.ExecStopping || latest.ExecState == ai.ExecCanceled || latest.ExecState == ai.ExecInterrupted {
				casAbortReason = "child_target_canceled_or_terminal"
				break
			}
			prevVer := latest.Version
			updated := latest.Clone()
			updated.Workdir = execWorkdir
			updated.WorktreeGitDir = gitDir
			updated.WorktreeInstanceID = instID
			updated.Branch = branchName
			updated.WorktreeDetached = wtDetached
			if updated.OriginBaseCommitSHA == "" && baseSHA != "" {
				updated.OriginBaseCommitSHA = baseSHA
			}
			updated.BaseCommitSHA = baseSHA
			updated.HeadCommitSHA = baseSHA
			updated.ChangesDigest = initialDigest
			updated.ExecState = ai.ExecRunning
			if updated.Availability == "" {
				updated.Availability = ai.AvailAvailable
			}
			updated.Version = prevVer + 1
			updated.UpdatedAt = time.Now()
			if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, updated, childSess.ID, execWorkdir, wantWritable); !ok {
				casAbortReason = reason
				break
			}
			err := hub.UpsertTargetCASRun(updated, spec.RunID, prevVer)
			if err == nil {
				casOK = true
				break
			}
			if !errors.Is(err, ai.ErrVersionConflict) {
				casAbortReason = "child_target_persist_failed: " + err.Error()
				break
			}
		}
		if !casOK {
			if casAbortReason == "" {
				casAbortReason = "child_target_cas_exhausted"
			}
			a.abortDelegatedChildBeforeLaunch(hub, rec, spec, execWorkdir, gitDir, instID, branchName, baseSHA, casAbortReason)
			return
		}
	}

	// Post-CAS final launch gate: re-verify window/manager liveness, target RunID
	// & ExecRunning state, dual-root ownership, availability, cleanup/land state,
	// writable permission, and Session/Hub/Disk worktree alignment AFTER any
	// synchronous Hub notification listeners have returned and BEFORE backend launch.
	expectedWorkdir := execWorkdir
	if expectedWorkdir == "" {
		expectedWorkdir = targetRepo
	}
	launchAbortReason := ""
	switch {
	case ctx.Err() != nil || a.winClosed.Load() || mgr == nil || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr:
		launchAbortReason = "window_or_manager_inactive"
	default:
		latest := hub.Target(spec.TargetID)
		switch {
		case latest == nil || latest.RunID != spec.RunID:
			launchAbortReason = "child_target_superseded_or_removed"
		case latest.ExecState != ai.ExecRunning:
			launchAbortReason = "child_target_not_running"
		default:
			if wantWritable {
				if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, latest, childSess.ID, expectedWorkdir, true); !ok {
					launchAbortReason = reason
				}
			} else {
				if latest.Availability != "" && latest.Availability != ai.AvailAvailable {
					launchAbortReason = "target_unavailable"
				} else if latest.CleanupState != "" && latest.CleanupState != ai.CleanupNone {
					launchAbortReason = "target_cleanup_active"
				} else if latest.LandState != "" && latest.LandState != ai.LandNone {
					launchAbortReason = "target_landed"
				}
			}
		}
	}
	if launchAbortReason != "" {
		a.abortDelegatedChildBeforeLaunch(hub, rec, spec, execWorkdir, gitDir, instID, branchName, baseSHA, launchAbortReason)
		return
	}

	registerActiveTurnRun(childSess.ID, spec.TargetID, spec.RunID)
	defer unregisterActiveTurnRun(childSess.ID, spec.RunID)

	var runErr error
	if execWorkdir != "" {
		runErr = mgr.SendPromptInWorktreeWait(ctx, childSess, backendID, prompt, nil, execWorkdir)
	} else if targetRepo != "" && eng != nil && !sameWorkspaceDir(targetRepo, eng.RootDir()) {
		runErr = mgr.SendPromptInWorktreeWait(ctx, childSess, backendID, prompt, nil, targetRepo)
	} else {
		runErr = mgr.SendPromptWait(ctx, childSess, backendID, prompt, nil)
	}

	if ai.IsPreBackendRejection(runErr) {
		<-mgr.SessionExitChan(childSess.ID)
		reason, _ := isPreBackendRejectError(runErr)
		if reason == "" {
			reason = runErr.Error()
		}
		a.abortDelegatedChildBeforeLaunch(hub, rec, spec, execWorkdir, gitDir, instID, branchName, baseSHA, reason)
		return
	}

	if errors.Is(runErr, ai.ErrTurnStillStopping) {
		if spec != nil {
			updateTargetExecStateCASRun(hub, spec.TargetID, spec.RunID, ai.ExecStopping)
		}
		<-mgr.SessionExitChan(childSess.ID)
	}

	var changedFiles []string
	var wtMeta *delegationWorktreeMeta
	if execWorkdir != "" {
		wtMeta, changedFiles = probeDelegationWorktreeMeta(execWorkdir, baseSHA)
	}

	summary := ""
	if snap, _, _, ok := mgr.SnapshotSession(rec.ChildSessionID); ok {
		for i := len(snap.Messages) - 1; i >= 0; i-- {
			if snap.Messages[i].Role == "assistant" {
				summary = strings.TrimSpace(snap.Messages[i].PlainText())
				if summary == "" {
					summary = strings.TrimSpace(snap.Messages[i].Error)
				}
				break
			}
		}
	}

	execState := ai.ExecCompleted
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, ai.ErrTurnStillStopping) {
			execState = ai.ExecCanceled
		} else {
			execState = ai.ExecFailed
		}
		if summary == "" {
			summary = runErr.Error()
		}
	}
	a.finishDelegatedAgent(hub, mgr, rec, spec, parentCanon, execState, summary, changedFiles, wtMeta)
}

// abortDelegatedChildBeforeLaunch cleanly stops a delegated child before any
// backend turn starts, marking the child target ExecInterrupted via CAS only if
// it still matches the expected RunID and is non-terminal (preserving any
// created worktree path metadata without deleting disk), and marking the
// delegation record stale/interrupted so no delivery or auto-wake fires.
func (a *App) abortDelegatedChildBeforeLaunch(
	hub *ai.Hub,
	rec *ai.DelegationRecord,
	spec *ai.TargetSpec,
	execWorkdir, gitDir, instID, branchName, baseSHA, reason string,
) {
	if hub != nil && spec != nil && strings.TrimSpace(spec.TargetID) != "" {
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(spec.TargetID)
			if latest == nil || latest.RunID != spec.RunID {
				break
			}
			prevVer := latest.Version
			updated := latest.Clone()
			changed := false
			if !updated.ExecState.IsTerminal() {
				updated.ExecState = ai.ExecInterrupted
				changed = true
			}
			if execWorkdir != "" && strings.TrimSpace(updated.Workdir) == "" {
				updated.Workdir = execWorkdir
				changed = true
			}
			if gitDir != "" && strings.TrimSpace(updated.WorktreeGitDir) == "" {
				updated.WorktreeGitDir = gitDir
				changed = true
			}
			if instID != "" && strings.TrimSpace(updated.WorktreeInstanceID) == "" {
				updated.WorktreeInstanceID = instID
				changed = true
			}
			if branchName != "" && strings.TrimSpace(updated.Branch) == "" {
				updated.Branch = branchName
				changed = true
			}
			if baseSHA != "" {
				if updated.OriginBaseCommitSHA == "" {
					updated.OriginBaseCommitSHA = baseSHA
					changed = true
				}
				if updated.BaseCommitSHA == "" {
					updated.BaseCommitSHA = baseSHA
					changed = true
				}
				if updated.HeadCommitSHA == "" {
					updated.HeadCommitSHA = baseSHA
					changed = true
				}
			}
			if !changed {
				break
			}
			updated.Version = prevVer + 1
			updated.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(updated, spec.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
				break
			}
		}
	}
	if hub != nil && rec != nil {
		_ = hub.Delegations().MarkStaleHistory(rec.DelegationID, reason)
	}
	a.postUI(func() {
		a.ai.sessionsDirty.Store(true)
	})
}

type deliveryMemberTargetPin struct {
	delegationID string
	targetID     string
	runID        string
	version      int64
}

// snapshotDeliveryTargetsValid verifies that every delegated child included in
// dlv has non-empty ChildTargetID and ChildRunID and still points to a live,
// non-superseded, available, non-cleaned, non-canceled/interrupted TargetSpec
// in hub, returning the pinned (TargetID, RunID, Version) snapshot for
// accept-point re-validation. Empty ChildTargetID or ChildRunID fails closed
// conservatively so incomplete/legacy records hold for manual confirmation.
func snapshotDeliveryTargetsValid(hub *ai.Hub, dlv *ai.PendingDelivery) ([]deliveryMemberTargetPin, bool) {
	if hub == nil || dlv == nil || len(dlv.DelegationIDs) == 0 {
		return nil, false
	}
	pins := make([]deliveryMemberTargetPin, 0, len(dlv.DelegationIDs))
	for _, did := range dlv.DelegationIDs {
		dRec, ok := hub.Delegations().Delegation(did)
		if !ok || dRec == nil {
			return nil, false
		}
		if dRec.DeliveryState == ai.DeliveryContextChanged {
			return nil, false
		}
		if dRec.ExecState == ai.ExecCanceled || dRec.ExecState == ai.ExecInterrupted {
			return nil, false
		}
		tid := strings.TrimSpace(dRec.ChildTargetID)
		wantRun := strings.TrimSpace(dRec.ChildRunID)
		if tid == "" || wantRun == "" {
			return nil, false
		}
		cur := hub.Target(tid)
		if cur == nil {
			return nil, false
		}
		if cur.RunID != wantRun {
			return nil, false
		}
		if cur.Availability != "" && cur.Availability != ai.AvailAvailable {
			return nil, false
		}
		if cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone {
			return nil, false
		}
		if cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted {
			return nil, false
		}
		pins = append(pins, deliveryMemberTargetPin{
			delegationID: dRec.DelegationID,
			targetID:     tid,
			runID:        cur.RunID,
			version:      cur.Version,
		})
	}
	return pins, true
}

// verifyDeliveryTargetsPinned re-verifies every delegated member in dlv against
// a previously captured pin snapshot and live Hub validity immediately before
// accepting an auto-wake delivery into the parent session.
func verifyDeliveryTargetsPinned(hub *ai.Hub, dlv *ai.PendingDelivery, pins []deliveryMemberTargetPin) bool {
	if hub == nil || dlv == nil || len(dlv.DelegationIDs) == 0 || len(pins) != len(dlv.DelegationIDs) {
		return false
	}
	for i, did := range dlv.DelegationIDs {
		pin := pins[i]
		if pin.delegationID != did || pin.targetID == "" || pin.runID == "" {
			return false
		}
		dRec, ok := hub.Delegations().Delegation(did)
		if !ok || dRec == nil {
			return false
		}
		if dRec.DeliveryState == ai.DeliveryContextChanged {
			return false
		}
		if dRec.ExecState == ai.ExecCanceled || dRec.ExecState == ai.ExecInterrupted {
			return false
		}
		if strings.TrimSpace(dRec.ChildTargetID) != pin.targetID || strings.TrimSpace(dRec.ChildRunID) != pin.runID {
			return false
		}
		cur := hub.Target(pin.targetID)
		if cur == nil {
			return false
		}
		if cur.RunID != pin.runID || cur.Version != pin.version {
			return false
		}
		if cur.Availability != "" && cur.Availability != ai.AvailAvailable {
			return false
		}
		if cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone {
			return false
		}
		if cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted {
			return false
		}
	}
	return true
}

// allDeliveryTargetsValid verifies that every delegated child included in dlv
// still points to a live, non-superseded, available TargetSpec in hub. If any
// group member's target was removed, superseded (RunID changed), marked
// unavailable, cleaned, canceled/interrupted, or lacks ChildTargetID/ChildRunID,
// auto-wake is downgraded to manual confirmation.
func allDeliveryTargetsValid(hub *ai.Hub, dlv *ai.PendingDelivery) bool {
	_, ok := snapshotDeliveryTargetsValid(hub, dlv)
	return ok
}

func (a *App) finishDelegatedAgent(
	hub *ai.Hub,
	mgr *ai.Manager,
	rec *ai.DelegationRecord,
	spec *ai.TargetSpec,
	parentCanon string,
	execState ai.ExecutionState,
	summary string,
	changedFiles []string,
	wtMeta *delegationWorktreeMeta,
) {
	childTargetID := strings.TrimSpace(rec.ChildTargetID)
	if childTargetID == "" && spec != nil {
		childTargetID = strings.TrimSpace(spec.TargetID)
	}
	expectedChildRunID := strings.TrimSpace(rec.ChildRunID)
	if expectedChildRunID == "" && spec != nil {
		expectedChildRunID = strings.TrimSpace(spec.RunID)
	}

	// P0-8: Validate child target existence & RunID BEFORE calling Complete!
	// If the child target was removed or its RunID was superseded, mark the
	// delegation as stale history without creating a PendingDelivery, waking the
	// parent, or recreating the removed target.
	if childTargetID != "" {
		curChild := hub.Target(childTargetID)
		if curChild == nil || (expectedChildRunID != "" && curChild.RunID != expectedChildRunID) {
			_ = hub.Delegations().MarkStaleHistory(rec.DelegationID, "child_target_superseded_or_removed")
			a.postUI(func() {
				a.ai.sessionsDirty.Store(true)
			})
			return
		}
	}

	replySessID := strings.TrimSpace(rec.ReplyToSessionID)
	if replySessID == "" {
		replySessID = rec.ParentSessionID
	}
	currentRepoCanon := a.sessionBoundRepoCanon(mgr, hub, replySessID)
	if currentRepoCanon == "" {
		currentRepoCanon = canonicalWorkspaceKey(parentCanon)
	}
	currentTargetID := a.currentTargetIDForSessionWithMgrHub(mgr, hub, replySessID)
	currentParentRunID := a.currentTargetRunIDForSessionWithMgrHub(mgr, hub, replySessID)
	stopEpoch := a.parentStopEpoch(replySessID)
	manuallyStopped := a.isParentManuallyStopped(replySessID)
	hasBlocking := mgr != nil && mgr.BlockingCount(replySessID) > 0

	parentCtx := ai.ParentDeliveryContext{
		RepoCanonicalID:     currentRepoCanon,
		CurrentTargetID:     currentTargetID,
		CurrentParentRunID:  currentParentRunID,
		StopEpoch:           stopEpoch,
		ManuallyStopped:     manuallyStopped,
		HasBlockingApproval: hasBlocking,
	}
	dlv, shouldAutoWake, err := hub.Delegations().Complete(rec.DelegationID, ai.DelegationResult{
		ExecState:    execState,
		Summary:      summary,
		ChangedFiles: changedFiles,
	}, parentCtx)
	if errors.Is(err, ai.ErrDelegationAlreadyTerminal) {
		return
	}
	if err == nil && dlv != nil && shouldAutoWake && !allDeliveryTargetsValid(hub, dlv) {
		_ = hub.Delegations().ReleaseDelivery(replySessID, dlv.DeliveryID, "group_member_target_invalidated")
		shouldAutoWake = false
	}

	applyTargetMeta := func(t *ai.TargetSpec) {
		t.ExecState = execState
		t.TouchedFiles = append([]string(nil), changedFiles...)
		if wtMeta != nil {
			if wtMeta.baseSHA != "" && t.OriginBaseCommitSHA == "" {
				t.OriginBaseCommitSHA = wtMeta.baseSHA
			}
			if wtMeta.baseSHA != "" && t.BaseCommitSHA == "" {
				t.BaseCommitSHA = wtMeta.baseSHA
			}
			if wtMeta.headSHA != "" {
				t.HeadCommitSHA = wtMeta.headSHA
			}
			if wtMeta.changesDigest != "" {
				t.ChangesDigest = wtMeta.changesDigest
			}
			if wtMeta.availability != "" {
				t.Availability = wtMeta.availability
			}
			t.UncommittedCount = wtMeta.uncommittedCount
			t.UntrackedCount = wtMeta.untrackedCount
			t.UnmergedCommits = wtMeta.unmergedCommits
		}
		t.UpdatedAt = time.Now()
	}

	if childTargetID != "" {
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(childTargetID)
			if latest == nil {
				// Never recreate a removed target!
				break
			}
			// Guard against delayed completions from an older RunID overwriting a newer run.
			if expectedChildRunID != "" && latest.RunID != expectedChildRunID {
				break
			}
			runIDForCAS := expectedChildRunID
			if runIDForCAS == "" {
				runIDForCAS = latest.RunID
			}
			prevVer := latest.Version
			applyTargetMeta(latest)
			latest.Version = prevVer + 1
			if upErr := hub.UpsertTargetCASRun(latest, runIDForCAS, prevVer); upErr == nil || !errors.Is(upErr, ai.ErrVersionConflict) {
				break
			}
		}
	}

	a.postUI(func() {
		a.ai.sessionsDirty.Store(true)
		if err != nil || dlv == nil || !shouldAutoWake {
			return
		}
		if a.ai.mgrAtomic.Load() != mgr || a.winClosed.Load() {
			return
		}
		if childTargetID != "" {
			liveChild := hub.Target(childTargetID)
			if liveChild == nil || (expectedChildRunID != "" && liveChild.RunID != expectedChildRunID) {
				_ = hub.Delegations().ReleaseDelivery(replySessID, dlv.DeliveryID, "group_member_target_invalidated")
				return
			}
		}
		if !allDeliveryTargetsValid(hub, dlv) {
			_ = hub.Delegations().ReleaseDelivery(replySessID, dlv.DeliveryID, "group_member_target_invalidated")
			return
		}
		if a.parentStopEpoch(replySessID) != rec.ParentStopEpoch {
			return
		}
		if a.isParentManuallyStopped(replySessID) {
			return
		}
		if mgr == nil || mgr.BlockingCount(replySessID) > 0 || mgr.IsRunning(replySessID) {
			return
		}
		if policy, hasPolicy := mgr.LatestEffectivePolicy(replySessID); hasPolicy && policy.Initialized && (policy.Deleted || policy.PendingRebind) {
			return
		}
		// Unconditional TargetID comparison (even when ReplyToTargetID == "").
		parentTargetID := a.currentTargetIDForSessionWithMgrHub(mgr, hub, replySessID)
		if parentTargetID != strings.TrimSpace(rec.ReplyToTargetID) {
			return
		}
		if wantParentRun := strings.TrimSpace(rec.ParentRunID); wantParentRun != "" &&
			a.currentTargetRunIDForSessionWithMgrHub(mgr, hub, replySessID) != wantParentRun {
			return
		}
		if a.sessionBoundRepoCanon(mgr, hub, replySessID) != canonicalWorkspaceKey(rec.RepoCanonicalID) {
			return
		}
		if parentTargetID != "" {
			if parentSpec := hub.Target(parentTargetID); parentSpec != nil && !a.canLaunchManagedTarget(hub, parentSpec) {
				return
			}
		}
		if hub.EffectiveReviewAccess(rec.RepoCanonicalID, a.windowID()) != ai.AccessManage {
			return
		}
		a.consumeAndSendPendingDelivery(replySessID, dlv.DeliveryID, true)
	})
}
