package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/git"
	"gode/internal/gitidentity"
	"gode/internal/theme"
)

var (
	findWindowAppByIDHook  func(winID string) *App
	snapshotWindowAppsHook func() []*App
)

type agentActiveVerify struct {
	targetID string
	workdir  string
}

type agentOpCancel struct {
	seq    uint64
	cancel context.CancelFunc
}

type agentsUIState struct {
	newTaskModalOpen bool
	newTaskPrompt    string
	newTaskRepo      string
	newTaskLocation  ai.TargetLocation
	newTaskPerm      ai.TargetPermission
	newTaskErr       string

	deleteModalOpen bool
	deleteTargetID  string
	deleteConfirm   ai.DeleteWorktreeConfirmation
	deleteBranch    bool
	deleteErr       string
	deleteBusy      bool

	reviewTabs      []*agentReviewTab
	activeReviewKey string

	opCancels        map[string]agentOpCancel     // protected by App.syncMu
	opCancelSeq      uint64                       // protected by App.syncMu
	activeVerifies   map[string]agentActiveVerify // protected by App.syncMu, keyed by verifyOpID
	listScroll       ui.ScrollState
	sessionsCache    []ai.SessionSummary
	sessionsLoadedAt time.Time
	sessionsLoading  bool
	hubUnsub         func()
}

func (a *App) registerAgentOpCancel(opKey string, cancel context.CancelFunc) uint64 {
	if a == nil || opKey == "" || cancel == nil {
		return 0
	}
	a.syncMu.Lock()
	if a.agents.opCancels == nil {
		a.agents.opCancels = make(map[string]agentOpCancel)
	}
	prev := a.agents.opCancels[opKey].cancel
	a.agents.opCancelSeq++
	seq := a.agents.opCancelSeq
	a.agents.opCancels[opKey] = agentOpCancel{seq: seq, cancel: cancel}
	a.syncMu.Unlock()
	if prev != nil {
		prev()
	}
	return seq
}

func (a *App) clearAgentOpCancel(opKey string, seq uint64) {
	if a == nil || opKey == "" {
		return
	}
	a.syncMu.Lock()
	if cur, ok := a.agents.opCancels[opKey]; ok && (seq == 0 || cur.seq == seq) {
		delete(a.agents.opCancels, opKey)
	}
	a.syncMu.Unlock()
}

func (a *App) cancelAgentOp(opKey string) bool {
	if a == nil || opKey == "" {
		return false
	}
	a.syncMu.Lock()
	cur, ok := a.agents.opCancels[opKey]
	if ok {
		delete(a.agents.opCancels, opKey)
	}
	a.syncMu.Unlock()
	if ok && cur.cancel != nil {
		cur.cancel()
		return true
	}
	return false
}

func (a *App) cancelAllAgentOps() {
	if a == nil {
		return
	}
	a.syncMu.Lock()
	cancels := a.agents.opCancels
	a.agents.opCancels = nil
	a.syncMu.Unlock()
	for _, entry := range cancels {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
}

func (a *App) registerActiveVerify(opID, targetID, workdir string) {
	opID = strings.TrimSpace(opID)
	if a == nil || opID == "" {
		return
	}
	a.syncMu.Lock()
	if a.agents.activeVerifies == nil {
		a.agents.activeVerifies = make(map[string]agentActiveVerify)
	}
	a.agents.activeVerifies[opID] = agentActiveVerify{
		targetID: strings.TrimSpace(targetID),
		workdir:  nonEmptyFSPath(workdir),
	}
	a.syncMu.Unlock()
}

func (a *App) unregisterActiveVerify(opID string) {
	opID = strings.TrimSpace(opID)
	if a == nil || opID == "" {
		return
	}
	a.syncMu.Lock()
	delete(a.agents.activeVerifies, opID)
	a.syncMu.Unlock()
}

func (a *App) hasActiveVerifyTarget(targetID, wtDir string) bool {
	if a == nil {
		return false
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	for _, v := range a.agents.activeVerifies {
		if targetID != "" && v.targetID == targetID {
			return true
		}
		if wtDir != "" && v.workdir != "" && (sameWorkspaceDir(wtDir, v.workdir) || pathIsWithinCanonicalDir(wtDir, v.workdir)) {
			return true
		}
	}
	return false
}

func (a *App) appHub() *ai.Hub {
	if a != nil && a.ai.delegationHub != nil {
		return a.ai.delegationHub
	}
	return ai.GlobalHub()
}

type agentTaskGroup int

const (
	agentGroupPending agentTaskGroup = iota
	agentGroupSnoozed
	agentGroupRunning
	agentGroupQueued
	agentGroupDone
)

type agentTaskItem struct {
	key              string
	targetID         string
	sessionID        string
	repoRoot         string
	repoName         string
	title            string
	location         ai.TargetLocation
	execState        ai.ExecutionState
	group            agentTaskGroup
	statusWord       string
	dotKind          string // "warning", "error", "violet", "accent", "muted", "success", "dim"
	hasSnoozed       bool
	canLocalUnsnooze bool
	worktreeOnly     bool
	updatedAt        time.Time
	targetSnapshot   *ai.TargetSpec
}

func (it agentTaskItem) reviewID() string {
	if it.targetID != "" {
		return it.targetID
	}
	if it.sessionID != "" {
		return "session:" + it.sessionID
	}
	return it.key
}

func (a *App) agentPendingSummary() (urgentTasks int, snoozedTasks int, failedTasks int) {
	urgentSessions := make(map[string]bool)
	snoozedSessions := make(map[string]bool)
	extraUrgent := 0
	extraSnoozed := 0

	if a.ai.mgr != nil {
		for _, ap := range a.ai.mgr.AllPendingApprovals() {
			key := strings.TrimSpace(ap.SessionID)
			if key == "" {
				key = "local-ap:" + ap.ID
			}
			if ap.Snoozed {
				snoozedSessions[key] = true
			} else {
				urgentSessions[key] = true
			}
		}
		for _, q := range a.ai.mgr.AllPendingQuestions() {
			key := strings.TrimSpace(q.SessionID)
			if key == "" {
				key = "local-q:" + q.ID
			}
			if q.Snoozed {
				snoozedSessions[key] = true
			} else {
				urgentSessions[key] = true
			}
		}
	}

	curWinID := strings.TrimSpace(a.windowID())
	for _, att := range a.appHub().WindowAttentions() {
		if curWinID != "" && att.WindowID == curWinID {
			continue
		}
		attUrgentFromMap := 0
		attSnoozedFromMap := 0
		for sid, kind := range att.BlockedSessions {
			sid = strings.TrimSpace(sid)
			if sid == "" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(kind)) {
			case "approval_snoozed", "question_snoozed", "snoozed":
				snoozedSessions[sid] = true
				attSnoozedFromMap++
			default:
				urgentSessions[sid] = true
				attUrgentFromMap++
			}
		}
		if attUrgentFromMap == 0 && att.PendingApprovals+att.PendingQuestions > 0 {
			extraUrgent += att.PendingApprovals + att.PendingQuestions
		}
		if attSnoozedFromMap == 0 {
			snz := att.SnoozedApprovals + att.SnoozedQuestions
			if snz == 0 {
				snz = att.SnoozedCount
			}
			if snz > 0 {
				extraSnoozed += snz
			}
		}
	}

	for key := range urgentSessions {
		delete(snoozedSessions, key)
	}
	urgentTasks = len(urgentSessions) + extraUrgent
	snoozedTasks = len(snoozedSessions) + extraSnoozed

	failedSeen := make(map[string]bool)
	for _, spec := range a.appHub().Targets() {
		if spec != nil && spec.TargetID != "" && !failedSeen[spec.TargetID] && spec.CleanupState != ai.CleanupCleaned && spec.VerifyState == ai.VerifyFailed {
			failedSeen[spec.TargetID] = true
			failedTasks++
		}
	}
	return urgentTasks, snoozedTasks, failedTasks
}

func (a *App) hasAgentAttention() bool {
	urgentTasks, _, failedTasks := a.agentPendingSummary()
	return urgentTasks > 0 || failedTasks > 0
}

func (a *App) agentPendingActionCount() int {
	urgentTasks, _, _ := a.agentPendingSummary()
	return urgentTasks
}

func (a *App) ensureAgentSessionsLoaded() {
	if a.ai.mgr == nil || a.ai.mgr.Store() == nil {
		return
	}
	needRefresh := a.agents.sessionsCache == nil || a.ai.sessionsDirty.Load() || time.Since(a.agents.sessionsLoadedAt) > 3*time.Second
	if !needRefresh {
		return
	}
	if a.isHeadless() {
		a.agents.sessionsCache = a.ai.mgr.Store().List("", "")
		a.agents.sessionsLoadedAt = time.Now()
		return
	}
	if a.agents.sessionsLoading {
		return
	}
	a.agents.sessionsLoading = true
	mgr := a.ai.mgrAtomic.Load()
	if mgr == nil || mgr.Store() == nil {
		a.agents.sessionsLoading = false
		return
	}
	go func() {
		list := mgr.Store().List("", "")
		a.postUI(func() {
			if a.ai.mgrAtomic.Load() != mgr {
				return
			}
			a.agents.sessionsLoading = false
			a.agents.sessionsCache = list
			a.agents.sessionsLoadedAt = time.Now()
		})
	}()
}

func (a *App) collectAgentTaskItems() []agentTaskItem {
	a.ensureAgentSessionsLoaded()

	activeApprovals := map[string]int{}
	snoozedApprovals := map[string]int{}
	activeQuestions := map[string]int{}
	snoozedQuestions := map[string]int{}
	localSnoozed := map[string]bool{}
	extraSessionIDs := make([]string, 0, 8)
	extraSeen := map[string]bool{}
	addExtraSession := func(sid string) {
		sid = strings.TrimSpace(sid)
		if sid == "" || extraSeen[sid] {
			return
		}
		extraSeen[sid] = true
		extraSessionIDs = append(extraSessionIDs, sid)
	}

	if a.ai.mgr != nil {
		for _, ap := range a.ai.mgr.AllPendingApprovals() {
			if ap.Snoozed {
				snoozedApprovals[ap.SessionID]++
				localSnoozed[ap.SessionID] = true
			} else {
				activeApprovals[ap.SessionID]++
			}
			addExtraSession(ap.SessionID)
		}
		for _, q := range a.ai.mgr.AllPendingQuestions() {
			if q.Snoozed {
				snoozedQuestions[q.SessionID]++
				localSnoozed[q.SessionID] = true
			} else {
				activeQuestions[q.SessionID]++
			}
			addExtraSession(q.SessionID)
		}
		if a.ai.activeID != "" {
			addExtraSession(a.ai.activeID)
		}
	}

	type crossWinBlockedEntry struct {
		windowID  string
		sessionID string
		kind      string
		repoRoot  string
	}
	var crossWinBlocked []crossWinBlockedEntry
	curWinID := a.windowID()
	hub := a.appHub()
	for _, att := range hub.WindowAttentions() {
		if curWinID != "" && att.WindowID == curWinID {
			continue
		}
		for sid, kind := range att.BlockedSessions {
			sid = strings.TrimSpace(sid)
			if sid == "" {
				continue
			}
			normKind := strings.ToLower(strings.TrimSpace(kind))
			switch normKind {
			case "approval":
				activeApprovals[sid]++
			case "question":
				activeQuestions[sid]++
			case "approval_snoozed", "snoozed":
				snoozedApprovals[sid]++
			case "question_snoozed":
				snoozedQuestions[sid]++
			default:
				activeApprovals[sid]++
			}
			repoFromAtt := ""
			if att.BlockedSessionRepos != nil {
				repoFromAtt = nonEmptyFSPath(att.BlockedSessionRepos[sid])
			}
			crossWinBlocked = append(crossWinBlocked, crossWinBlockedEntry{
				windowID:  att.WindowID,
				sessionID: sid,
				kind:      normKind,
				repoRoot:  repoFromAtt,
			})
		}
	}

	reviewSessions := map[string]bool{}
	if a.eng != nil && a.eng.PendingReviewCount() > 0 {
		for _, f := range a.eng.AgentEditedReviews() {
			for _, sid := range f.SessionIDs {
				if sid != "" {
					reviewSessions[sid] = true
				}
			}
		}
	}

	classify := func(
		sessID string,
		spec *ai.TargetSpec,
		running bool,
	) (group agentTaskGroup, statusWord, dotKind string, hasSnoozed bool) {
		hasActAppr := sessID != "" && activeApprovals[sessID] > 0
		hasActQ := sessID != "" && activeQuestions[sessID] > 0
		hasSnzAppr := sessID != "" && snoozedApprovals[sessID] > 0
		hasSnzQ := sessID != "" && snoozedQuestions[sessID] > 0
		hasSnoozed = hasSnzAppr || hasSnzQ

		switch {
		case hasActAppr:
			return agentGroupPending, a.tr("待审批", "Approval"), "warning", hasSnoozed
		case hasActQ:
			return agentGroupPending, a.tr("待回答", "Question"), "warning", hasSnoozed
		case spec != nil && spec.VerifyState == ai.VerifyFailed && spec.CleanupState != ai.CleanupCleaned:
			return agentGroupPending, a.tr("验证失败", "Verify Failed"), "error", hasSnoozed
		case hasSnzAppr:
			return agentGroupSnoozed, a.tr("待审批", "Approval"), "dim", true
		case hasSnzQ:
			return agentGroupSnoozed, a.tr("待回答", "Question"), "dim", true
		case running || (spec != nil && spec.ExecState.IsActive()):
			return agentGroupRunning, a.tr("运行中", "Running"), "accent", false
		case spec != nil && spec.ExecState == ai.ExecQueued:
			return agentGroupQueued, a.tr("排队中", "Queued"), "muted", false
		case spec != nil && spec.ExecState == ai.ExecCompleted && spec.LandState == ai.LandNone && spec.CleanupState == ai.CleanupNone &&
			((spec.Location == ai.LocationWorktree && (len(spec.TouchedFiles) > 0 || spec.UncommittedCount > 0 || spec.UnmergedCommits > 0)) ||
				(sessID != "" && reviewSessions[sessID])):
			return agentGroupPending, a.tr("待审阅", "Review"), "violet", false
		case spec == nil && sessID != "" && reviewSessions[sessID]:
			return agentGroupPending, a.tr("待审阅", "Review"), "violet", false
		default:
			if spec != nil {
				switch spec.ExecState {
				case ai.ExecFailed:
					return agentGroupDone, a.tr("失败", "Failed"), "error", false
				case ai.ExecCanceled:
					return agentGroupDone, a.tr("已取消", "Canceled"), "dim", false
				case ai.ExecInterrupted:
					return agentGroupDone, a.tr("已中断", "Interrupted"), "warning", false
				}
			}
			return agentGroupDone, a.tr("已完成", "Done"), "success", false
		}
	}

	seenTargets := map[string]bool{}
	seenSessions := map[string]bool{}
	items := make([]agentTaskItem, 0, 16)

	// 1. Aggregate Hub TargetSpecs first (authoritative for worktrees & Live FIFO tasks).
	for _, spec := range a.appHub().Targets() {
		if spec == nil || spec.TargetID == "" {
			continue
		}
		if seenTargets[spec.TargetID] {
			continue
		}
		seenTargets[spec.TargetID] = true
		if spec.SessionID != "" {
			seenSessions[spec.SessionID] = true
		}

		running := spec.ExecState.IsActive()
		title := strings.TrimSpace(spec.Title)
		if spec.SessionID != "" && a.ai.mgr != nil {
			if snap, isRun, _, ok := a.ai.mgr.SnapshotSession(spec.SessionID); ok {
				if isRun {
					running = true
				}
				if title == "" {
					title = strings.TrimSpace(snap.Title)
				}
			}
		}
		if title == "" {
			title = a.tr("并行任务", "Agent Task")
		}
		repoRoot := nonEmptyFSPath(spec.RepoCanonicalID)
		if repoRoot == "" {
			repoRoot = nonEmptyFSPath(spec.Workdir)
		}
		repoName := strings.TrimSpace(spec.RepoName)
		if repoName == "" && repoRoot != "" {
			repoName = filepath.Base(safeCleanWorktreePath(repoRoot))
		}
		if repoName == "" {
			repoName = a.tr("工作区", "Workspace")
		}

		grp, statusWord, dotKind, hasSnoozed := classify(spec.SessionID, spec, running)
		ts := spec.UpdatedAt
		if ts.IsZero() {
			ts = spec.CreatedAt
		}
		items = append(items, agentTaskItem{
			key:              "tgt:" + spec.TargetID,
			targetID:         spec.TargetID,
			sessionID:        spec.SessionID,
			repoRoot:         repoRoot,
			repoName:         repoName,
			title:            title,
			location:         spec.Location,
			execState:        spec.ExecState,
			group:            grp,
			statusWord:       statusWord,
			dotKind:          dotKind,
			hasSnoozed:       hasSnoozed,
			canLocalUnsnooze: spec.SessionID != "" && localSnoozed[spec.SessionID],
			worktreeOnly:     spec.Location == ai.LocationWorktree || spec.SessionID == "",
			updatedAt:        ts,
			targetSnapshot:   spec,
		})
	}

	// 2. Aggregate live/in-memory sessions (approvals, questions, active) and persisted sessions, deduped by sessionID.
	addSession := func(sid, wsRoot, wsName, title string, updatedAt time.Time, hasMessages bool) {
		sid = strings.TrimSpace(sid)
		if sid == "" || seenSessions[sid] {
			return
		}
		running := a.ai.mgr != nil && a.ai.mgr.IsRunning(sid)
		hasSignal := running || activeApprovals[sid] > 0 || activeQuestions[sid] > 0 || snoozedApprovals[sid] > 0 || snoozedQuestions[sid] > 0 || reviewSessions[sid]
		if !hasMessages && !hasSignal {
			return
		}
		seenSessions[sid] = true
		if wsRoot == "" && a.eng != nil {
			wsRoot = a.eng.RootDir()
		}
		if wsName == "" && wsRoot != "" {
			wsName = filepath.Base(safeCleanWorktreePath(wsRoot))
		}
		if wsName == "" {
			wsName = a.tr("工作区", "Workspace")
		}
		title = strings.TrimSpace(title)
		if title == "" {
			title = a.tr("对话任务", "Conversation")
		}
		grp, statusWord, dotKind, hasSnoozed := classify(sid, nil, running)
		items = append(items, agentTaskItem{
			key:              "sess:" + sid,
			sessionID:        sid,
			repoRoot:         wsRoot,
			repoName:         wsName,
			title:            title,
			location:         ai.LocationLive,
			execState:        ai.ExecCompleted,
			group:            grp,
			statusWord:       statusWord,
			dotKind:          dotKind,
			hasSnoozed:       hasSnoozed,
			canLocalUnsnooze: localSnoozed[sid],
			updatedAt:        updatedAt,
		})
	}

	if a.ai.mgr != nil {
		for _, sid := range extraSessionIDs {
			if seenSessions[sid] {
				continue
			}
			if snap, _, _, ok := a.ai.mgr.SnapshotSession(sid); ok {
				addSession(snap.ID, snap.WorkspaceRoot, filepath.Base(safeCleanWorktreePath(snap.WorkspaceRoot)), snap.Title, snap.UpdatedAt, len(snap.Messages) > 0)
			} else {
				addSession(sid, "", "", a.ai.mgr.SessionTitle(sid), time.Now(), false)
			}
		}
		for _, sum := range a.agents.sessionsCache {
			addSession(sum.ID, sum.WorkspaceRoot, sum.WorkspaceName, sum.Title, sum.UpdatedAt, sum.TurnCount > 0)
		}
	}

	// 3. Surface any cross-window blocked sessions that don't yet have a TargetSpec or local session record.
	for _, cw := range crossWinBlocked {
		if seenSessions[cw.sessionID] {
			continue
		}
		seenSessions[cw.sessionID] = true
		repoRoot := nonEmptyFSPath(cw.repoRoot)
		if repoRoot == "" {
			if roots := hub.WindowRoots(cw.windowID); len(roots) > 0 {
				repoRoot = roots[0]
			}
		}
		repoName := a.tr("其他窗口", "Other Window")
		if repoRoot != "" {
			repoName = filepath.Base(safeCleanWorktreePath(repoRoot))
		}
		grp, statusWord, dotKind, hasSnoozed := classify(cw.sessionID, nil, false)
		title := a.tr("其他窗口待处理会话", "Pending Session in Another Window")
		switch cw.kind {
		case "question":
			title = a.tr("其他窗口待回答提问", "Pending Question in Another Window")
		case "question_snoozed":
			title = a.tr("其他窗口已延后提问", "Snoozed Question in Another Window")
		case "approval":
			title = a.tr("其他窗口待审批请求", "Pending Approval in Another Window")
		case "approval_snoozed", "snoozed":
			title = a.tr("其他窗口已延后审批", "Snoozed Approval in Another Window")
		}
		items = append(items, agentTaskItem{
			key:        "cw:" + cw.windowID + ":" + cw.sessionID,
			sessionID:  cw.sessionID,
			repoRoot:   repoRoot,
			repoName:   repoName,
			title:      title,
			location:   ai.LocationLive,
			execState:  ai.ExecRunning,
			group:      grp,
			statusWord: statusWord,
			dotKind:    dotKind,
			hasSnoozed: hasSnoozed,
			updatedAt:  time.Now(),
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].group != items[j].group {
			return items[i].group < items[j].group
		}
		if !items[i].updatedAt.Equal(items[j].updatedAt) {
			return items[i].updatedAt.After(items[j].updatedAt)
		}
		return items[i].key < items[j].key
	})
	return items
}

func (a *App) agentsSidebarView(c *ui.Context, p theme.Palette) {
	ui.Column(c.Key("agents-sidebar")).Fill().Children(func() {
		// Clean 38px header: Agents title + quiet "+ 新建" pill
		ui.Row(c.Key("agents-sidebar-header")).Height(38).FillWidth().Shrink(0).
			Padding(0, 10).Gap(6).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconAI, 14, p.AIViolet)
			ui.Text(c, a.tr("并行任务", "Agents")).FontSize(12.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine()

			newBtn := ui.Row(c.Key("agents-new-btn")).Height(22).Padding(0, 8).Gap(3).Center().Shrink(0).
				Radius(theme.RadiusRow).Background(p.Hover).BorderWidth(1).BorderColor(p.Border).
				Cursor(ui.CursorPointer).Role(ui.RoleButton).
				Label(a.tr("新建任务", "New Task")).
				Tooltip(a.tr("新建并行 Agent 任务", "Start a new Agent task")).
				Transition(theme.HoverTransition())
			if newBtn.Hovered() {
				newBtn.Background(p.CurrentFile)
			}
			newBtn.Children(func() {
				ui.Text(c, a.tr("+ 新建", "+ New")).FontSize(11).TextColor(p.Text).SingleLine()
			})
			if newBtn.Clicked() {
				a.openNewAgentTaskModal()
			}
		})

		items := a.collectAgentTaskItems()
		if len(items) == 0 {
			ui.Column(c.Key("agents-empty")).Grow(1).FillWidth().Center().Padding(20).Gap(6).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 22, p.TextDim)
				ui.Text(c, a.tr("暂无并行任务", "No agent tasks yet")).FontSize(12).Bold().TextColor(p.TextMuted)
				ui.Text(c, a.tr("点击右上角「+ 新建」启动 Worktree 或工作区任务", "Click \"+ New\" to start a worktree or workspace task")).
					FontSize(11).TextColor(p.TextDim).Wrap()
			})
			return
		}

		groups := []struct {
			id    agentTaskGroup
			title string
		}{
			{agentGroupPending, a.tr("待处理", "Needs Attention")},
			{agentGroupSnoozed, a.tr("稍后处理", "Snoozed")},
			{agentGroupRunning, a.tr("运行中", "Running")},
			{agentGroupQueued, a.tr("排队中", "Queued")},
			{agentGroupDone, a.tr("已完成", "Completed")},
		}

		ui.Scroll(c.Key("agents-list-scroll")).TrackScroll(&a.agents.listScroll).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
			ui.Column(c).FillWidth().Padding(6, 6, 12, 6).Gap(8).Children(func() {
				for _, g := range groups {
					var bucket []agentTaskItem
					for _, it := range items {
						if it.group == g.id {
							bucket = append(bucket, it)
						}
					}
					if len(bucket) == 0 {
						continue
					}
					ui.Column(c.Key(fmt.Sprintf("agents-grp-%d", g.id))).FillWidth().Gap(2).Children(func() {
						ui.Row(c).FillWidth().Height(22).Padding(0, 6).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Text(c, g.title).FontSize(10.5).Bold().TextColor(p.TextDim).SingleLine()
							ui.Textf(c, "%d", len(bucket)).FontSize(10).TextColor(p.TextDim).FontFeatures("tnum").SingleLine()
						})
						for _, it := range bucket {
							a.renderAgentTaskRow(c, p, it)
						}
					})
				}
			})
		})
	})
}

func (a *App) agentDotColor(p theme.Palette, kind string) ui.Color {
	switch kind {
	case "warning":
		return p.Warning
	case "error":
		return p.Error
	case "violet":
		return p.AIViolet
	case "accent":
		return p.Accent
	case "success":
		return p.Success
	case "muted":
		return p.TextMuted
	default:
		return p.TextDim
	}
}

func (a *App) renderAgentTaskRow(c *ui.Context, p theme.Palette, it agentTaskItem) {
	isActive := (it.sessionID != "" && it.sessionID == a.ai.activeID) ||
		(a.agents.activeReviewKey != "" && a.agents.activeReviewKey == agentReviewKeyForID(it.reviewID()))

	row := ui.Column(c.Key("agent-row:"+it.key)).FillWidth().Padding(6, 8).Gap(3).
		Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Label(it.repoName + " " + it.statusWord + " " + it.title).
		Transition(theme.HoverTransition())
	hovered := row.Hovered()
	if isActive {
		row.Background(p.CurrentFile)
	} else if hovered {
		row.Background(p.Hover)
	}

	dotCol := a.agentDotColor(p, it.dotKind)
	statusCol := dotCol
	if it.dotKind == "success" || it.dotKind == "dim" || it.dotKind == "muted" {
		statusCol = p.TextMuted
	}

	var actionClicked bool
	row.Children(func() {
		// Line 1: 7px status dot + repo name + quiet 1-word status + (optional 恢复) + hover ↗ review icon
		ui.Row(c).FillWidth().Height(17).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(dotCol)
			ui.Text(c, it.repoName).FontSize(11).TextColor(p.TextMuted).MaxWidth(96).SingleLine().Ellipsis("…")
			ui.Text(c, it.statusWord).FontSize(10.5).TextColor(statusCol).SingleLine().Shrink(0)
			ui.Box(c).Grow(1).MinWidth(0)

			if hovered {
				openBtn := ui.Row(c.Key("agent-review-btn:" + it.key)).Width(18).Height(18).Center().Shrink(0).
					Radius(4).Cursor(ui.CursorPointer).Role(ui.RoleButton).
					Label(a.tr("打开审阅: ", "Open Review: ") + it.title).
					Tooltip(a.tr("在中间区打开审阅标签", "Open review tab in center"))
				if openBtn.Hovered() {
					openBtn.Background(p.Hover)
				}
				openBtn.Children(func() {
					ui.Text(c, "↗").FontSize(11).TextColor(p.TextMuted).SingleLine()
				})
				if openBtn.Clicked() {
					actionClicked = true
					a.openAgentReviewTab(it.reviewID(), false)
				}
			}

			if it.group == agentGroupSnoozed && it.canLocalUnsnooze && it.sessionID != "" && a.ai.mgr != nil {
				resume := ui.Row(c.Key("agent-unsnooze:"+it.key)).Height(17).Padding(0, 5).Center().Shrink(0).
					Radius(4).Cursor(ui.CursorPointer).Role(ui.RoleButton).
					Label(a.tr("恢复", "Resume")).
					Tooltip(a.tr("恢复待处理请求", "Unsnooze pending request"))
				if resume.Hovered() {
					resume.Background(p.Accent.Alpha(0.14))
				}
				resume.Children(func() {
					ui.Text(c, a.tr("恢复", "Resume")).FontSize(10).Bold().TextColor(p.Accent).SingleLine()
				})
				if resume.Clicked() {
					actionClicked = true
					a.ai.mgr.UnsnoozeSession(it.sessionID)
				}
			}
		})

		// Line 2: single-line ellipsized title
		ui.Row(c).FillWidth().Padding(0, 0, 0, 13).AlignItems(ui.Center).Children(func() {
			titleLbl := ui.Text(c, it.title).FontSize(12).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if isActive {
				titleLbl.Bold()
			}
		})
	})

	if row.Clicked() && !actionClicked {
		a.onClickAgentTaskRow(it)
	}
}

func (a *App) onClickAgentTaskRow(it agentTaskItem) {
	access := a.appHub().EffectiveReviewAccess(it.repoRoot, a.windowID())
	if access == ai.AccessReadOnlyPreview {
		if !FocusExistingWindowWith(it.repoRoot, func(target *App) {
			if it.sessionID != "" && target.ai.mgr != nil {
				_ = target.ai.mgr.GetRuntime(it.repoRoot, it.sessionID)
				target.selectAIConversation(it.sessionID)
				target.ai.show = true
			}
			if it.worktreeOnly || it.execState == ai.ExecQueued || it.sessionID == "" {
				target.openAgentReviewTab(it.reviewID(), false)
			}
		}) {
			a.notifyToast(
				a.tr("所属窗口已打开该仓库", "Repository Open in Another Window"),
				a.tr("点击行右侧 ↗ 可在当前窗口以只读预览方式查看。", "Click ↗ on the row for a read-only preview in this window."),
				"info",
			)
		}
		return
	}

	if it.sessionID != "" && a.ai.mgr != nil {
		_ = a.ai.mgr.GetRuntime(it.repoRoot, it.sessionID)
		a.selectAIConversation(it.sessionID)
		a.ai.show = true
	}
	if it.worktreeOnly || it.execState == ai.ExecQueued || it.sessionID == "" {
		a.openAgentReviewTab(it.reviewID(), false)
	}
}

func (a *App) defaultAgentRepo() string {
	if a.eng != nil {
		if r := canonicalAgentDir(a.eng.RootDir()); r != "" {
			return r
		}
	}
	return canonicalAgentDir(a.activeGitRootDir())
}

func (a *App) availableAgentRepos() []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		canon := canonicalAgentDir(dir)
		if canon == "" {
			return
		}
		if seen[canon] {
			return
		}
		seen[canon] = true
		out = append(out, canon)
	}
	if a.eng != nil {
		for _, r := range a.eng.WorkspaceRoots() {
			add(r.Dir)
		}
		add(a.eng.RootDir())
	}
	if nonEmptyFSPath(a.activeGitRoot) != "" {
		add(a.activeGitRoot)
	}
	return out
}

func (a *App) openNewAgentTaskModal() {
	a.agents.newTaskPrompt = ""
	a.agents.newTaskRepo = a.defaultAgentRepo()
	a.agents.newTaskLocation = ai.LocationWorktree
	a.agents.newTaskPerm = ai.PermRequireApproval
	a.agents.newTaskErr = ""
	a.agents.newTaskModalOpen = true
}

func (a *App) newAgentTaskModalView(c *ui.Context, p theme.Palette) {
	if !a.agents.newTaskModalOpen {
		return
	}
	repos := a.availableAgentRepos()
	if a.agents.newTaskRepo == "" && len(repos) > 0 {
		a.agents.newTaskRepo = repos[0]
	}
	if a.agents.newTaskLocation == "" {
		a.agents.newTaskLocation = ai.LocationWorktree
	}
	if a.agents.newTaskPerm == "" {
		a.agents.newTaskPerm = ai.PermRequireApproval
	}

	wincDialog(c, p, &a.agents.newTaskModalOpen, 520, 0, true, func() {
		ui.Column(c.Key("agents-new-modal")).FillWidth().Children(func() {
			// Header
			ui.Row(c).Height(40).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 14, p.AIViolet)
				ui.Text(c, a.tr("新建并行任务", "New Agent Task")).FontSize(13).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "agents-new-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.agents.newTaskModalOpen = false
				}
			})

			ui.Column(c).Padding(16).Gap(12).FillWidth().Children(func() {
				// Prompt
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Text(c, a.tr("任务目标", "Task Prompt")).FontSize(11.5).Bold().TextColor(p.TextMuted)
					ui.TextInput(c.Key("agents-new-prompt"), &a.agents.newTaskPrompt).FillWidth().AutoFocus().
						Placeholder(a.tr("描述要交给 Agent 执行的任务…", "Describe what the agent should work on…"))
				})

				// Repo picker
				if len(repos) > 0 {
					ui.Column(c).FillWidth().Gap(5).Children(func() {
						ui.Text(c, a.tr("目标仓库", "Repository")).FontSize(11.5).Bold().TextColor(p.TextMuted)
						ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
							for _, repo := range repos {
								r := repo
								sel := git.SamePath(a.agents.newTaskRepo, r) || safeCleanWorktreePath(a.agents.newTaskRepo) == r
								btn := ui.Row(c.Key("agents-new-repo:"+r)).Height(24).Padding(0, 8).Gap(5).AlignItems(ui.Center).
									Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(filepath.Base(r))
								if sel {
									btn.Background(p.Accent.Alpha(0.16)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.4))
								} else {
									btn.Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
								}
								btn.Children(func() {
									theme.DrawIcon(c, theme.IconFolder, 12, p.TextMuted)
									t := ui.Text(c, filepath.Base(r)).FontSize(11.5).SingleLine()
									if sel {
										t.Bold().TextColor(p.Accent)
									} else {
										t.TextColor(p.Text)
									}
								})
								if btn.Clicked() {
									a.agents.newTaskRepo = r
								}
							}
						})
					})
				}

				// Execution location
				ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("执行位置", "Location")).FontSize(11.5).Bold().TextColor(p.TextMuted).Width(64)
					wincSegControl(c, p, "agents-new-loc", string(a.agents.newTaskLocation), []wincSegOption{
						{Value: string(ai.LocationWorktree), Label: a.tr("独立 Worktree", "Isolated Worktree")},
						{Value: string(ai.LocationLive), Label: a.tr("Live 工作区", "Live Workspace")},
					}, func(v string) {
						a.agents.newTaskLocation = ai.TargetLocation(v)
					})
				})

				// Permission
				ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("权限策略", "Permission")).FontSize(11.5).Bold().TextColor(p.TextMuted).Width(64)
					wincSegControl(c, p, "agents-new-perm", string(a.agents.newTaskPerm), []wincSegOption{
						{Value: string(ai.PermRequireApproval), Label: a.tr("缓冲审阅", "Require Approval")},
						{Value: string(ai.PermAutomatic), Label: a.tr("自动放行", "Automatic")},
						{Value: string(ai.PermReadOnly), Label: a.tr("只读探索", "Read-Only")},
					}, func(v string) {
						a.agents.newTaskPerm = ai.TargetPermission(v)
					})
				})

				// Contextual 1-line notice
				notice, isWarn := a.newAgentTaskNotice()
				noticeCol := p.TextMuted
				noticeBg := p.GroupBg
				noticeBorder := p.Border
				if isWarn {
					noticeCol = p.Warning
					noticeBg = p.Warning.Alpha(0.10)
					noticeBorder = p.Warning.Alpha(0.32)
				}
				ui.Row(c.Key("agents-new-notice")).FillWidth().Padding(8, 10).Gap(6).AlignItems(ui.Center).
					Radius(theme.RadiusRow).Background(noticeBg).BorderWidth(1).BorderColor(noticeBorder).Children(func() {
					ic := theme.IconInfo
					if isWarn {
						ic = theme.IconAlert
					}
					theme.DrawIcon(c, ic, 13, noticeCol)
					ui.Text(c, notice).FontSize(11).TextColor(noticeCol).Grow(1).MinWidth(0).Wrap()
				})

				if a.agents.newTaskErr != "" {
					ui.Text(c, a.agents.newTaskErr).FontSize(11).TextColor(p.Error).Wrap()
				}

				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Padding(4, 0, 0, 0).Children(func() {
					if wincPillBtn(c, p, "agents-new-cancel", a.tr("取消", "Cancel"), false) {
						a.agents.newTaskModalOpen = false
					}
					if wincPillBtn(c, p, "agents-new-submit", a.tr("启动任务", "Start Task"), true) {
						a.submitNewAgentTask()
					}
				})
			})
		})
	})
}

func (a *App) newAgentTaskNotice() (string, bool) {
	repo := nonEmptyFSPath(a.agents.newTaskRepo)
	if repo == "" {
		repo = a.defaultAgentRepo()
	}
	canon := canonicalAgentDir(repo)
	if canon != "" && (a.agents.newTaskLocation == ai.LocationWorktree || a.agents.newTaskPerm != ai.PermReadOnly) {
		if a.appHub().EffectiveReviewAccess(canon, a.windowID()) != ai.AccessManage {
			return a.tr("该仓库已由其他窗口管理，无法在当前窗口启动写任务，请前往所属窗口操作。", "This repository is managed by another window; open the owning window to start write tasks."), true
		}
	}
	if a.agents.newTaskLocation == ai.LocationWorktree {
		return a.tr("基于当前已提交 HEAD 创建独立 Worktree，不会修改当前工作区文件。", "Creates an isolated Git worktree from committed HEAD without touching live files."), false
	}
	if a.agents.newTaskPerm == ai.PermReadOnly {
		return a.tr("只读探索可在当前工作区并行执行，不占用 Live 写入队列。", "Read-only exploration runs concurrently in the live workspace without blocking writers."), false
	}
	sched := a.appHub().Scheduler()
	if holder := sched.Holder(canon); holder != "" {
		qLen := len(sched.Queue(canon))
		return fmt.Sprintf(a.tr("当前工作区已有活跃写入任务，提交后将按 FIFO 排队等待（第 %d 位）。", "Another live writer is active; this task will queue in FIFO order (#%d)."), qLen+1), true
	}
	return a.tr("将在当前工作区直接执行；同一工作区同时仅允许 1 个 Live 写入任务（FIFO）。", "Runs directly in the live workspace; at most 1 live writer runs at a time (FIFO)."), false
}

func mapPermissionToSessionConfig(perm ai.TargetPermission) (ai.AgentMode, ai.ApprovalPolicy) {
	switch perm {
	case ai.PermReadOnly:
		return ai.ModeAsk, ai.ApprovalReadOnly
	case ai.PermAutomatic:
		return ai.ModeAgent, ai.ApprovalAuto
	default:
		return ai.ModeAgent, ai.ApprovalReview
	}
}

func makeAgentWorktreeBranchAndDir(repoRoot, title string) (branch, wtDir string) {
	slug := strings.ToLower(strings.TrimSpace(title))
	var sb strings.Builder
	lastDash := false
	for _, r := range slug {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			lastDash = false
		} else if !lastDash && sb.Len() > 0 {
			sb.WriteByte('-')
			lastDash = true
		}
		if sb.Len() >= 20 {
			break
		}
	}
	cleanSlug := strings.Trim(sb.String(), "-")
	if cleanSlug == "" {
		cleanSlug = "task"
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", repoRoot, time.Now().UnixNano())))
	suffix := hex.EncodeToString(sum[:3])
	branch = fmt.Sprintf("agent/%s-%s", cleanSlug, suffix)
	cleanRepo := canonicalAgentDir(repoRoot)
	parent := filepath.Dir(cleanRepo)
	baseName := filepath.Base(cleanRepo)
	wtDir = filepath.Join(parent, ".gode-worktrees", fmt.Sprintf("%s-%s-%s", baseName, cleanSlug, suffix))
	return branch, wtDir
}

func (a *App) submitNewAgentTask() {
	prompt := strings.TrimSpace(a.agents.newTaskPrompt)
	if prompt == "" {
		a.agents.newTaskErr = a.tr("请输入任务目标。", "Please enter a task prompt.")
		return
	}
	repoRoot := nonEmptyFSPath(a.agents.newTaskRepo)
	if repoRoot == "" {
		repoRoot = a.defaultAgentRepo()
	}
	if repoRoot == "" {
		a.agents.newTaskErr = a.tr("未找到可用仓库目录。", "No repository directory available.")
		return
	}
	canonRepo := canonicalAgentDir(repoRoot)
	if canonRepo == "" {
		a.agents.newTaskErr = a.tr("未找到可用仓库目录。", "No repository directory available.")
		return
	}
	loc := a.agents.newTaskLocation
	if loc == "" {
		loc = ai.LocationWorktree
	}
	perm := a.agents.newTaskPerm
	if perm == "" {
		perm = ai.PermRequireApproval
	}

	hub := a.appHub()
	if (loc == ai.LocationWorktree || perm != ai.PermReadOnly) && hub.EffectiveReviewAccess(canonRepo, a.windowID()) != ai.AccessManage {
		a.agents.newTaskErr = a.tr(
			"该仓库已由其他窗口管理，无法在当前窗口启动写任务，请前往所属窗口操作。",
			"This repository is managed by another window; open the owning window to start write tasks.",
		)
		return
	}

	bID, bKind, model := a.defaultAIBackendAndModel()
	mode, approval := mapPermissionToSessionConfig(perm)
	title := ai.DeriveTitleFromPrompt(prompt)

	targetID := ai.NewTargetID()
	runID := ai.NewRunID()
	execWorkdir := canonRepo
	branch := ""
	if loc == ai.LocationWorktree {
		branch, execWorkdir = makeAgentWorktreeBranchAndDir(canonRepo, title)
	}

	sess := ai.NewDraftSession(canonRepo, bID, bKind, model, mode, approval)
	sess.Title = title
	sess.TargetID = targetID
	sess.BoundRepoRoot = canonRepo
	sess.BoundWorkdir = execWorkdir
	if loc == ai.LocationWorktree {
		sess.BoundIsWorktree = true
	}
	if perm == ai.PermReadOnly {
		sess.ForceReadOnly = true
		sess.Mode = ai.ModeAsk
		sess.Approval = ai.ApprovalReadOnly
	}
	if a.ai.mgr != nil {
		a.ai.mgr.PutSession(sess)
	}

	now := time.Now()
	spec := &ai.TargetSpec{
		TargetID:        targetID,
		RunID:           runID,
		Version:         1,
		SessionID:       sess.ID,
		RepoCanonicalID: canonRepo,
		RepoName:        filepath.Base(canonRepo),
		Workdir:         execWorkdir,
		Branch:          branch,
		Title:           sess.Title,
		Provider:        bID,
		Location:        loc,
		Permission:      perm,
		ExecState:       ai.ExecRunning,
		Availability:    ai.AvailAvailable,
		LandState:       ai.LandNone,
		CleanupState:    ai.CleanupNone,
		VerifyCmd:       "go test ./...",
		VerifyState:     ai.VerifyUnverified,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	// Capture physical directory identity + initial git commit/branch/digest
	// metadata for Live targets before admission/queueing/launch so in-place
	// directory swaps or symlink retargets fail closed.
	var livePhysID livePhysicalDirIdentity
	if loc == ai.LocationLive {
		livePhysID = a.captureLiveExecutionDirIdentity(repoRoot, repoRoot)
		if physErr := livePhysID.verify(); physErr != nil {
			a.agents.newTaskErr = a.tr("目标工作目录不可用或身份校验失败: ", "Target workspace directory is unavailable or invalid: ") + physErr.Error()
			return
		}
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		st := gitStatusInDir(probeCtx, canonRepo)
		if st.IsRepo {
			spec.OriginBaseCommitSHA = st.HeadSHA
			spec.BaseCommitSHA = st.HeadSHA
			spec.HeadCommitSHA = st.HeadSHA
			spec.Branch = st.Branch
			spec.ChangesDigest, _ = computeChangesDigestWithStatusChecked(probeCtx, canonRepo, nil, st)
		}
		probeCancel()
		if a.eng != nil {
			spec.BufferVersions = a.eng.BufferVersionsInDir(canonRepo)
			var dirty []string
			for _, d := range a.eng.DirtyFilesInDir(canonRepo) {
				dirty = append(dirty, d.RelPath)
			}
			sort.Strings(dirty)
			spec.DirtyBuffers = dirty
			spec.BufferDirty = len(dirty) > 0
		}
	}

	if loc == ai.LocationLive && perm != ai.PermReadOnly {
		entry := ai.LiveWriteEntry{
			TargetID:      spec.TargetID,
			RunID:         spec.RunID,
			SessionID:     sess.ID,
			Prompt:        prompt,
			OwnerWindowID: a.windowID(),
			EnqueuedAt:    now,
		}
		slotKey, granted, pos := hub.Scheduler().AcquireOrQueueEntryKey(canonRepo, entry)
		if slotKey == "" {
			slotKey = canonRepo
		}
		if !granted {
			recordQueuedLivePhysicalDir(spec.TargetID, spec.RunID, livePhysID)
			spec.ExecState = ai.ExecQueued
			if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
				deleteQueuedLivePhysicalDir(spec.TargetID, spec.RunID)
				hub.Scheduler().CancelQueued(slotKey, spec.TargetID)
				a.agents.newTaskErr = err.Error()
				return
			}
			a.agents.newTaskModalOpen = false
			a.agents.newTaskErr = ""
			a.openAgentReviewTab(spec.TargetID, false)
			a.notifyToast(
				a.tr("任务已加入 Live FIFO 队列", "Task Queued (Live FIFO)"),
				fmt.Sprintf(a.tr("当前排队第 %d 位，可在审阅页一键转为独立 Worktree 并行执行。", "Queued at position #%d; promote to an isolated worktree anytime."), pos),
				"info",
			)
			return
		}
		handle := reserveLiveRunHandle(slotKey, spec.TargetID, spec.RunID, a.windowID(), a.ai.mgrAtomic.Load(), sess.ID, nil)
		handle.setPhysicalDir(livePhysID)
		if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
			handle.abortBeforeLaunch()
			if next, hasNext := hub.Scheduler().CompleteRunAndTakeNext(slotKey, spec.TargetID, spec.RunID); hasNext && next != nil {
				go dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			}
			a.agents.newTaskErr = err.Error()
			return
		}
		latest := hub.Target(spec.TargetID)
		wantWritable := sessionWantsWritable(a.ai.mgrAtomic.Load(), sess, spec)
		eligible, _ := a.canLaunchManagedTargetWithPolicy(hub, latest, sess.ID, canonRepo, wantWritable)
		if latest == nil ||
			latest.RunID != spec.RunID ||
			latest.ExecState != ai.ExecRunning ||
			!eligible ||
			a.verifyLiveTargetPhysicalIdentity(sess.ID) != nil ||
			!hub.Scheduler().IsActiveHolder(slotKey, spec.TargetID, spec.RunID) ||
			handle.isCancelRequested() {
			handle.abortBeforeLaunch()
			markWokenTargetInterruptedCAS(hub, spec.TargetID, spec.RunID)
			if next, hasNext := hub.Scheduler().CompleteRunAndTakeNext(slotKey, spec.TargetID, spec.RunID); hasNext && next != nil {
				go dispatchWokenLiveWriteEntry(hub, nil, slotKey, next)
			}
			a.agents.newTaskModalOpen = false
			a.agents.newTaskErr = ""
			return
		}
		a.agents.newTaskModalOpen = false
		a.agents.newTaskErr = ""
		a.selectAIConversation(sess.ID)
		a.ai.show = true
		a.launchLiveTargetAsync(latest, sess, bID, prompt, true)
		return
	}

	if loc == ai.LocationLive {
		recordLiveSessionPhysicalDir(sess.ID, livePhysID)
		if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
			clearLiveSessionPhysicalDir(sess.ID)
			a.agents.newTaskErr = err.Error()
			return
		}
		latest := hub.Target(spec.TargetID)
		wantWritable := sessionWantsWritable(a.ai.mgrAtomic.Load(), sess, spec)
		eligible, _ := a.canLaunchManagedTargetWithPolicy(hub, latest, sess.ID, canonRepo, wantWritable)
		if latest == nil || latest.RunID != spec.RunID || latest.ExecState != ai.ExecRunning || !eligible || a.verifyLiveTargetPhysicalIdentity(sess.ID) != nil {
			clearLiveSessionPhysicalDir(sess.ID)
			markWokenTargetInterruptedCAS(hub, spec.TargetID, spec.RunID)
			a.agents.newTaskModalOpen = false
			a.agents.newTaskErr = ""
			return
		}
		a.agents.newTaskModalOpen = false
		a.agents.newTaskErr = ""
		a.selectAIConversation(sess.ID)
		a.ai.show = true
		a.launchLiveTargetAsync(latest, sess, bID, prompt, false)
		return
	}

	// Isolated Worktree execution
	if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
		a.agents.newTaskErr = err.Error()
		return
	}
	a.agents.newTaskModalOpen = false
	a.agents.newTaskErr = ""
	a.openAgentReviewTab(spec.TargetID, false)
	a.launchWorktreeTargetAsync(spec, sess, bID, prompt, canonRepo, branch, execWorkdir)
}

func (a *App) launchLiveTargetAsync(spec *ai.TargetSpec, sess *ai.Session, backendID, prompt string, holdsLiveLock bool) {
	a.launchLiveTargetAsyncWithMgr(a.ai.mgrAtomic.Load(), spec, sess, backendID, prompt, holdsLiveLock)
}

func (a *App) launchLiveTargetAsyncWithMgr(mgr *ai.Manager, spec *ai.TargetSpec, sess *ai.Session, backendID, prompt string, holdsLiveLock bool) {
	hub := a.appHub()
	if mgr == nil || spec == nil || sess == nil || hub == nil {
		if holdsLiveLock && hub != nil && spec != nil {
			wd := ""
			if h := lookupLiveRunHandle(spec.TargetID, spec.RunID); h != nil {
				wd = nonEmptyFSPath(h.workdir)
				h.abortBeforeLaunch()
			}
			if wd == "" {
				wd = nonEmptyFSPath(spec.Workdir)
			}
			if wd == "" {
				wd = nonEmptyFSPath(spec.RepoCanonicalID)
			}
			if wd != "" {
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(wd, spec.TargetID, spec.RunID); ok && nextEntry != nil {
					go dispatchWokenLiveWriteEntry(hub, a, wd, nextEntry)
				}
			}
		}
		return
	}
	targetID := spec.TargetID
	expectedRunID := spec.RunID
	workdir := nonEmptyFSPath(spec.Workdir)
	if workdir == "" {
		workdir = nonEmptyFSPath(spec.RepoCanonicalID)
	}
	var handle *liveRunHandle
	slotKey := workdir
	if holdsLiveLock {
		handle = lookupLiveRunHandle(targetID, expectedRunID)
		if handle != nil && nonEmptyFSPath(handle.workdir) != "" {
			slotKey = handle.workdir
		} else if workdir != "" {
			if k := hub.Scheduler().SlotKey(workdir); k != "" {
				slotKey = k
			}
		}
	}
	slotRunID := expectedRunID
	if holdsLiveLock && slotKey != "" && !hub.Scheduler().IsActiveHolder(slotKey, targetID, expectedRunID) {
		if holder := hub.Scheduler().HolderEntry(slotKey); holder != nil && holder.TargetID == targetID && holder.RunID == "" {
			slotRunID = ""
		}
	}
	if holdsLiveLock && handle == nil {
		latest := hub.Target(targetID)
		wantWritable := sessionWantsWritable(mgr, sess, spec)
		eligible, _ := a.canLaunchManagedTargetWithPolicy(hub, latest, sess.ID, workdir, wantWritable)
		if latest == nil ||
			latest.RunID != expectedRunID ||
			(latest.ExecState != ai.ExecRunning && latest.ExecState != ai.ExecStarting) ||
			!eligible ||
			(slotKey != "" && !hub.Scheduler().IsActiveHolder(slotKey, targetID, slotRunID)) {
			markWokenTargetInterruptedCAS(hub, targetID, expectedRunID)
			if slotKey != "" {
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, slotRunID); ok && nextEntry != nil {
					go dispatchWokenLiveWriteEntry(hub, nil, slotKey, nextEntry)
				}
			}
			return
		}
		handle = reserveLiveRunHandle(slotKey, targetID, expectedRunID, a.windowID(), mgr, sess.ID, nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.launchLiveTargetAsyncWithHandle(mgr, spec, sess, backendID, prompt, holdsLiveLock, slotRunID, handle, ctx, cancel, false)
}

func (a *App) launchLiveTargetAsyncWithHandle(
	mgr *ai.Manager,
	spec *ai.TargetSpec,
	sess *ai.Session,
	backendID, prompt string,
	holdsLiveLock bool,
	slotRunID string,
	handle *liveRunHandle,
	ctx context.Context,
	cancel context.CancelFunc,
	alreadyLaunching bool,
) {
	hub := a.appHub()
	if mgr == nil || spec == nil || sess == nil || hub == nil {
		slotKey := ""
		if handle != nil {
			slotKey = nonEmptyFSPath(handle.workdir)
		}
		if !alreadyLaunching && handle != nil {
			handle.abortBeforeLaunch()
		} else if handle != nil {
			handle.finish()
		}
		if cancel != nil {
			cancel()
		}
		if holdsLiveLock && hub != nil && spec != nil {
			if slotKey == "" {
				slotKey = nonEmptyFSPath(spec.Workdir)
			}
			if slotKey == "" {
				slotKey = nonEmptyFSPath(spec.RepoCanonicalID)
			}
			if slotKey != "" {
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, spec.TargetID, slotRunID); ok && nextEntry != nil {
					go dispatchWokenLiveWriteEntry(hub, a, slotKey, nextEntry)
				}
			}
		}
		return
	}
	targetID := spec.TargetID
	expectedRunID := spec.RunID
	workdir := nonEmptyFSPath(spec.Workdir)
	if workdir == "" {
		workdir = nonEmptyFSPath(spec.RepoCanonicalID)
	}
	slotKey := workdir
	if handle != nil && nonEmptyFSPath(handle.workdir) != "" {
		slotKey = handle.workdir
	} else if holdsLiveLock && workdir != "" {
		if k := hub.Scheduler().SlotKey(workdir); k != "" {
			slotKey = k
		}
	}
	sessID := sess.ID
	if handle == nil {
		registerLiveSlotMgr(targetID, expectedRunID, mgr)
	}
	if ctx == nil || cancel == nil {
		ctx, cancel = context.WithCancel(context.Background())
	}
	opKey := "live:" + targetID
	opSeq := a.registerAgentOpCancel(opKey, cancel)

	go func() {
		defer func() {
			if handle != nil {
				handle.finish()
			} else {
				unregisterLiveSlotMgr(targetID, expectedRunID)
				clearLiveSessionPhysicalDir(sessID)
			}
		}()
		defer a.clearAgentOpCancel(opKey, opSeq)
		defer cancel()

		// Ensure pre-run git metadata is populated for Live targets only when
		// the pinned physical directory identity still matches.
		prePhysErr := a.verifyLiveTargetPhysicalIdentity(sessID)
		if prePhysErr == nil && handle != nil {
			prePhysErr = handle.verifyPhysicalDir()
		}
		if prePhysErr == nil && workdir != "" {
			probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
			st := gitStatusInDir(probeCtx, workdir)
			probeCancel()
			if st.IsRepo && a.verifyLiveTargetPhysicalIdentity(sessID) == nil {
				for attempt := 0; attempt < 3; attempt++ {
					cur := hub.Target(targetID)
					if cur == nil || cur.RunID != expectedRunID {
						break
					}
					prevVer := cur.Version
					if cur.OriginBaseCommitSHA == "" {
						cur.OriginBaseCommitSHA = st.HeadSHA
					}
					if cur.BaseCommitSHA == "" {
						cur.BaseCommitSHA = st.HeadSHA
					}
					cur.HeadCommitSHA = st.HeadSHA
					if st.Branch != "" {
						cur.Branch = st.Branch
					}
					cur.Version = prevVer + 1
					cur.UpdatedAt = time.Now()
					if err := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
						break
					}
				}
			}
		}

		// Re-check cancellation / window close / unified target eligibility /
		// physical directory identity / run-scoped slot ownership right before
		// starting the backend so a window-close release, ownership takeover,
		// directory swap, or target state change (missing/merged/cleanup/read-only)
		// that raced with pre-run probing never launches a backend.
		latestBeforeStart := hub.Target(targetID)
		wantWritable := sessionWantsWritable(mgr, sess, nil)
		eligibleBeforeStart, _ := a.canLaunchManagedTargetWithPolicy(hub, latestBeforeStart, sessID, workdir, wantWritable)
		physDriftBeforeStart := prePhysErr != nil || a.verifyLiveTargetPhysicalIdentity(sessID) != nil || (handle != nil && handle.verifyPhysicalDir() != nil)
		abortedBeforeStart := ctx.Err() != nil ||
			isLiveSlotWindowDraining(targetID, expectedRunID) ||
			(handle != nil && handle.isCancelRequested()) ||
			physDriftBeforeStart ||
			latestBeforeStart == nil ||
			latestBeforeStart.RunID != expectedRunID ||
			(latestBeforeStart.ExecState != ai.ExecRunning && latestBeforeStart.ExecState != ai.ExecStarting) ||
			!eligibleBeforeStart
		if !abortedBeforeStart && holdsLiveLock {
			if slotKey != "" && !hub.Scheduler().IsActiveHolder(slotKey, targetID, slotRunID) {
				abortedBeforeStart = true
			}
		}
		if !abortedBeforeStart && holdsLiveLock && !alreadyLaunching && handle != nil {
			if !handle.beginLaunch(cancel) {
				abortedBeforeStart = true
			}
		}
		if abortedBeforeStart {
			draining := isLiveSlotWindowDraining(targetID, expectedRunID) ||
				(handle != nil && handle.isCancelRequested()) ||
				physDriftBeforeStart ||
				a.winClosed.Load() ||
				!eligibleBeforeStart
			if !alreadyLaunching && handle != nil {
				handle.abortBeforeLaunch()
			}
			for attempt := 0; attempt < 3; attempt++ {
				latest := hub.Target(targetID)
				if latest == nil || latest.RunID != expectedRunID || latest.ExecState.IsTerminal() {
					break
				}
				prevVer := latest.Version
				if draining {
					latest.ExecState = ai.ExecInterrupted
				} else {
					latest.ExecState = ai.ExecCanceled
				}
				latest.Version = prevVer + 1
				latest.UpdatedAt = time.Now()
				if err := hub.UpsertTargetCASRun(latest, expectedRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
					break
				}
			}
			var nextEntry *ai.LiveWriteEntry
			if holdsLiveLock {
				nextEntry, _ = hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, slotRunID)
			}
			if handle != nil {
				handle.finish()
			}
			if nextEntry != nil {
				dispatchWokenLiveWriteEntry(hub, nil, slotKey, nextEntry)
			}
			a.postUI(func() {
				a.ai.sessionsDirty.Store(true)
			})
			return
		}

		var runErr error
		if strings.TrimSpace(prompt) != "" {
			registerActiveTurnRun(sessID, targetID, expectedRunID)
			defer unregisterActiveTurnRun(sessID, expectedRunID)
			runErr = mgr.SendPromptWait(ctx, sess, backendID, prompt, nil)
		}

		// Long cancel drain: keep the Live write lock held and mark ExecStopping
		// until the backend truly unwinds via SessionExitChan (unless physical
		// directory drift already occurred, in which case we keep ExecInterrupted).
		if errors.Is(runErr, ai.ErrTurnStillStopping) {
			if handle == nil || handle.verifyOrDrifted() == nil {
				for attempt := 0; attempt < 3; attempt++ {
					latest := hub.Target(targetID)
					if latest == nil || latest.RunID != expectedRunID || latest.ExecState.IsTerminal() {
						break
					}
					prevVer := latest.Version
					latest.ExecState = ai.ExecStopping
					latest.Version = prevVer + 1
					latest.UpdatedAt = time.Now()
					if err := hub.UpsertTargetCASRun(latest, expectedRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
						break
					}
				}
			}
			<-mgr.SessionExitChan(sessID)
		}

		// If releaseWindowLiveSchedulerWithMgr initiated window-close draining,
		// ensure the backend has completely exited, converge Hub state to
		// ExecInterrupted (never overwriting an already-terminal state), and
		// skip post-run git probing so the closing window never races with a
		// woken successor window.
		if isLiveSlotWindowDraining(targetID, expectedRunID) || (handle != nil && handle.isCancelRequested()) {
			<-mgr.SessionExitChan(sessID)
			unregisterActiveTurnRun(sessID, expectedRunID)
			for attempt := 0; attempt < 3; attempt++ {
				latest := hub.Target(targetID)
				if latest == nil || latest.RunID != expectedRunID || latest.ExecState.IsTerminal() {
					break
				}
				prevVer := latest.Version
				latest.ExecState = ai.ExecInterrupted
				latest.Version = prevVer + 1
				latest.UpdatedAt = time.Now()
				if err := hub.UpsertTargetCASRun(latest, expectedRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
					break
				}
			}
			var nextEntry *ai.LiveWriteEntry
			if holdsLiveLock {
				nextEntry, _ = hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, slotRunID)
			}
			if handle != nil {
				handle.finish()
			}
			if nextEntry != nil {
				dispatchWokenLiveWriteEntry(hub, nil, slotKey, nextEntry)
			}
			a.postUI(func() {
				a.ai.sessionsDirty.Store(true)
			})
			return
		}

		if runErr != nil && !errors.Is(runErr, ai.ErrSessionBusy) {
			<-mgr.SessionExitChan(sessID)
		}
		unregisterActiveTurnRun(sessID, expectedRunID)

		// Capture post-run git metadata before updating Hub & releasing FIFO lock
		// unless another path (such as process-level window drain) already finalized
		// this target run OR the physical directory identity drifted mid-run.
		postPhysErr := a.verifyLiveTargetPhysicalIdentity(sessID)
		if postPhysErr == nil && handle != nil {
			postPhysErr = handle.verifyOrDrifted()
		}
		var finalSt git.StatusSnapshot
		var finalDigest string
		alreadyFinal := false
		if cur := hub.Target(targetID); cur == nil || cur.RunID != expectedRunID || cur.ExecState.IsTerminal() {
			alreadyFinal = true
		}
		if !alreadyFinal && postPhysErr == nil && workdir != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			finalSt = gitStatusInDir(probeCtx, workdir)
			finalDigest, _ = computeChangesDigestWithStatusChecked(probeCtx, workdir, nil, finalSt)
			probeCancel()
			// Re-verify physical directory identity after post-run git probing
			// so a swap occurring during probing never attributes replacement
			// repo state to the original target.
			if err := a.verifyLiveTargetPhysicalIdentity(sessID); err != nil {
				postPhysErr = err
				finalSt = git.StatusSnapshot{}
				finalDigest = ""
			} else if handle != nil {
				if err := handle.verifyPhysicalDir(); err != nil {
					postPhysErr = err
					finalSt = git.StatusSnapshot{}
					finalDigest = ""
				}
			}
		}

		// Update Hub target FIRST in worker goroutine (before postUI and lock handoff).
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(targetID)
			if latest == nil || latest.RunID != expectedRunID || latest.ExecState.IsTerminal() {
				break
			}
			prevVer := latest.Version
			prevDigest := latest.ChangesDigest
			if postPhysErr == nil && finalSt.IsRepo {
				if latest.OriginBaseCommitSHA == "" {
					latest.OriginBaseCommitSHA = finalSt.HeadSHA
				}
				if latest.BaseCommitSHA == "" {
					latest.BaseCommitSHA = finalSt.HeadSHA
				}
				latest.HeadCommitSHA = finalSt.HeadSHA
				if finalSt.Branch != "" {
					latest.Branch = finalSt.Branch
				}
				latest.UncommittedCount = len(finalSt.Staged) + countTrackedUnstaged(finalSt.Unstaged)
				latest.UntrackedCount = countUntracked(finalSt.Unstaged)
				latest.TouchedFiles = collectStatusRelPaths(finalSt)
			}
			if postPhysErr == nil && finalDigest != "" {
				latest.ChangesDigest = finalDigest
				if prevDigest != "" && finalDigest != prevDigest && latest.VerifyState == ai.VerifyPassed {
					latest.InvalidateVerification()
				}
			}
			switch {
			case postPhysErr != nil || isLiveSlotWindowDraining(targetID, expectedRunID) || (handle != nil && handle.isCancelRequested()):
				latest.ExecState = ai.ExecInterrupted
			case runErr == nil:
				latest.ExecState = ai.ExecCompleted
			case errors.Is(runErr, ai.ErrTurnStillStopping), errors.Is(runErr, context.Canceled):
				latest.ExecState = ai.ExecCanceled
			default:
				latest.ExecState = ai.ExecFailed
			}
			latest.Version = prevVer + 1
			latest.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(latest, expectedRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
				break
			}
		}

		// Atomically release & take next queued Live writer IN THE WORKER GOROUTINE
		// using run-scoped CompleteRunAndTakeNext, finish handle so any drain waiter
		// unwinds, and route to its owning live window!
		var nextEntry *ai.LiveWriteEntry
		if holdsLiveLock {
			nextEntry, _ = hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, slotRunID)
		}
		if handle != nil {
			handle.finish()
		}
		if nextEntry != nil {
			dispatchWokenLiveWriteEntry(hub, a, slotKey, nextEntry)
		}

		a.postUI(func() {
			a.ai.sessionsDirty.Store(true)
		})
	}()
}

func findWindowAppByHubID(winID string) *App {
	winID = strings.TrimSpace(winID)
	if winID == "" {
		return nil
	}
	if findWindowAppByIDHook != nil {
		if candidate := findWindowAppByIDHook(winID); candidate != nil {
			return candidate
		}
	}
	if snapshotWindowAppsHook != nil {
		for _, candidate := range snapshotWindowAppsHook() {
			if candidate != nil && candidate.windowID() == winID {
				return candidate
			}
		}
	}
	for _, candidate := range snapshotWindowApps() {
		if candidate != nil && candidate.windowID() == winID {
			return candidate
		}
	}
	winRegMu.Lock()
	var matched *App
	for app, id := range windowHubIDs {
		if id == winID {
			matched = app
			break
		}
	}
	winRegMu.Unlock()
	return matched
}

func findLiveWindowAppByID(winID string) *App {
	winID = strings.TrimSpace(winID)
	if winID == "" {
		return nil
	}
	if findWindowAppByIDHook != nil {
		if candidate := findWindowAppByIDHook(winID); candidate != nil && !candidate.winClosed.Load() {
			return candidate
		}
		return nil
	}
	if snapshotWindowAppsHook != nil {
		for _, candidate := range snapshotWindowAppsHook() {
			if candidate != nil && !candidate.winClosed.Load() && candidate.windowID() == winID {
				return candidate
			}
		}
	}
	for _, candidate := range snapshotWindowApps() {
		if candidate != nil && !candidate.winClosed.Load() && candidate.windowID() == winID {
			return candidate
		}
	}
	winRegMu.Lock()
	var matched *App
	for app, id := range windowHubIDs {
		if id == winID {
			matched = app
			break
		}
	}
	winRegMu.Unlock()
	if matched != nil && !matched.winClosed.Load() {
		return matched
	}
	return nil
}

func windowOwnsLiveWriteTarget(hub *ai.Hub, winID, workdir string, spec *ai.TargetSpec) bool {
	if hub == nil {
		return false
	}
	winID = strings.TrimSpace(winID)
	wd := nonEmptyFSPath(workdir)
	if wd == "" && spec != nil {
		wd = nonEmptyFSPath(spec.Workdir)
	}
	if wd != "" && hub.EffectiveReviewAccess(wd, winID) != ai.AccessManage {
		return false
	}
	if spec != nil {
		if specWD := nonEmptyFSPath(spec.Workdir); specWD != "" && hub.EffectiveReviewAccess(specWD, winID) != ai.AccessManage {
			return false
		}
		if repoID := nonEmptyFSPath(spec.RepoCanonicalID); repoID != "" && hub.EffectiveReviewAccess(repoID, winID) != ai.AccessManage {
			return false
		}
	}
	return true
}

func markWokenTargetInterruptedCAS(hub *ai.Hub, targetID, expectedRunID string) {
	if hub == nil || strings.TrimSpace(targetID) == "" {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		latest := hub.Target(targetID)
		if latest == nil {
			break
		}
		if expectedRunID != "" && latest.RunID != expectedRunID {
			break
		}
		if latest.ExecState != ai.ExecQueued && !latest.ExecState.IsActive() {
			break
		}
		prevVer := latest.Version
		latest.ExecState = ai.ExecInterrupted
		latest.Version = prevVer + 1
		latest.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(latest, latest.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
			break
		}
	}
}

// dispatchWokenLiveWriteEntry routes a woken LiveWriteEntry to its owning live
// window (or fallbackApp when OwnerWindowID is empty or matches fallbackApp).
// If the owning window is closed, unavailable, or no longer owns AccessManage
// for the target repository/workdir, it marks the target ExecInterrupted via
// strict RunID/Version CAS and advances the FIFO queue.
func dispatchWokenLiveWriteEntry(hub *ai.Hub, fallbackApp *App, slotWorkdir string, entry *ai.LiveWriteEntry) {
	if hub == nil {
		return
	}
	curEntry := entry
	for curEntry != nil {
		var owner *App
		ownerID := strings.TrimSpace(curEntry.OwnerWindowID)
		if ownerID != "" {
			if fallbackApp != nil && !fallbackApp.winClosed.Load() && fallbackApp.windowID() == ownerID {
				owner = fallbackApp
			} else {
				owner = findLiveWindowAppByID(ownerID)
			}
		} else if fallbackApp != nil && !fallbackApp.winClosed.Load() {
			owner = fallbackApp
		}

		spec := hub.Target(curEntry.TargetID)
		slotKey := nonEmptyFSPath(curEntry.SlotKey)
		if slotKey == "" {
			slotKey = nonEmptyFSPath(slotWorkdir)
		}
		workdir := slotKey
		if spec != nil {
			if specWD := nonEmptyFSPath(spec.Workdir); specWD != "" {
				workdir = specWD
			} else if specRepo := nonEmptyFSPath(spec.RepoCanonicalID); specRepo != "" {
				workdir = specRepo
			}
		}
		if slotKey == "" {
			slotKey = workdir
		}

		// Re-verify the woken queued entry's physical directory identity before
		// routing/launching it; fail closed and advance the queue if the
		// physical directory was swapped or replaced by a symlink while queued.
		if verifyQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID, slotKey, workdir) != nil {
			deleteQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID)
			if spec != nil {
				markWokenTargetInterruptedCAS(hub, curEntry.TargetID, curEntry.RunID)
			}
			if slotKey == "" {
				return
			}
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			curEntry = next
			continue
		}

		if owner != nil && !owner.winClosed.Load() {
			if ownerMgr := owner.ai.mgrAtomic.Load(); ownerMgr != nil {
				sid := strings.TrimSpace(curEntry.SessionID)
				if sid == "" && spec != nil {
					sid = strings.TrimSpace(spec.SessionID)
				}
				wantWritable := true
				if sid != "" {
					if snap, ok := ownerMgr.SessionSnapshot(sid); ok {
						wantWritable = !snap.ForceReadOnly && snap.Mode != ai.ModeAsk && snap.Mode != ai.ModePlan
					}
				}
				eligible := true
				if spec != nil {
					eligible, _ = owner.canLaunchManagedTargetWithPolicy(hub, spec, sid, workdir, wantWritable)
				}
				if eligible && windowOwnsLiveWriteTarget(hub, owner.windowID(), workdir, spec) {
					owner.startWokenLiveWriteEntry(hub, ownerMgr, slotKey, curEntry)
					return
				}
			}
		}

		if spec != nil {
			markWokenTargetInterruptedCAS(hub, curEntry.TargetID, curEntry.RunID)
		}
		if slotKey == "" {
			return
		}
		next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
		if !ok || next == nil {
			return
		}
		curEntry = next
	}
}

// startWokenLiveWriteEntry dispatches a LiveWriteEntry promoted by
// CompleteRunAndTakeNext directly from the worker goroutine without relying on
// per-window prompt maps or postUI callbacks. If a woken entry is stale,
// unrunnable, or its window lost AccessManage ownership while queued or during
// the ExecQueued -> ExecRunning CAS notification, it marks it terminal via
// strict CAS and advances the FIFO queue via dispatchWokenLiveWriteEntry so
// cross-window waiters never starve and an unowned window never starts a backend.
func (a *App) startWokenLiveWriteEntry(hub *ai.Hub, mgr *ai.Manager, slotWorkdir string, entry *ai.LiveWriteEntry) {
	if hub == nil || entry == nil {
		return
	}
	curEntry := entry
	for curEntry != nil {
		slotKey := nonEmptyFSPath(curEntry.SlotKey)
		if slotKey == "" {
			slotKey = nonEmptyFSPath(slotWorkdir)
		}
		if ownerID := strings.TrimSpace(curEntry.OwnerWindowID); ownerID != "" && a != nil && ownerID != a.windowID() {
			dispatchWokenLiveWriteEntry(hub, a, slotKey, curEntry)
			return
		}
		nextSpec := hub.Target(curEntry.TargetID)
		if nextSpec == nil {
			deleteQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID)
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			return
		}
		workdir := nonEmptyFSPath(nextSpec.Workdir)
		if workdir == "" {
			workdir = nonEmptyFSPath(nextSpec.RepoCanonicalID)
		}
		if workdir == "" {
			workdir = slotKey
		}
		if slotKey == "" {
			if k := hub.Scheduler().SlotKey(workdir); k != "" {
				slotKey = k
			} else {
				slotKey = workdir
			}
		}
		if nextSpec.ExecState != ai.ExecQueued || (curEntry.RunID != "" && nextSpec.RunID != curEntry.RunID) {
			deleteQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID)
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			return
		}
		queuedPhysID, hasQueuedPhys := lookupQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID)
		if verifyQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID, slotKey, workdir) != nil {
			deleteQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID)
			markWokenTargetInterruptedCAS(hub, curEntry.TargetID, curEntry.RunID)
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			return
		}
		prompt := strings.TrimSpace(curEntry.Prompt)
		sid := strings.TrimSpace(curEntry.SessionID)
		if sid == "" {
			sid = strings.TrimSpace(nextSpec.SessionID)
		}
		var sess *ai.Session
		if mgr != nil && sid != "" {
			if rt := mgr.GetRuntime(nextSpec.RepoCanonicalID, sid); rt != nil {
				sess = rt.Session
			}
		}
		wantWritable := sessionWantsWritable(mgr, sess, nil)
		preEligible, _ := a.canLaunchManagedTargetWithPolicy(hub, nextSpec, sid, workdir, wantWritable)
		if a == nil || !preEligible || !windowOwnsLiveWriteTarget(hub, a.windowID(), workdir, nextSpec) {
			markWokenTargetInterruptedCAS(hub, curEntry.TargetID, curEntry.RunID)
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			return
		}

		if mgr == nil || sess == nil || prompt == "" {
			prevVer := nextSpec.Version
			nextSpec.ExecState = ai.ExecFailed
			nextSpec.Version = prevVer + 1
			nextSpec.UpdatedAt = time.Now()
			_ = hub.UpsertTargetCASRun(nextSpec, nextSpec.RunID, prevVer)
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			return
		}

		mgr.UpdateSession(sess.ID, func(s *ai.Session) {
			s.TargetID = nextSpec.TargetID
			if nextSpec.RepoCanonicalID != "" {
				s.BoundRepoRoot = nextSpec.RepoCanonicalID
			}
			if workdir != "" {
				s.BoundWorkdir = workdir
			}
		})

		handleRunID := strings.TrimSpace(curEntry.RunID)
		if handleRunID == "" {
			handleRunID = strings.TrimSpace(nextSpec.RunID)
		}
		turnCtx, turnCancel := context.WithCancel(context.Background())
		handle := reserveLiveRunHandle(slotKey, curEntry.TargetID, handleRunID, a.windowID(), mgr, sess.ID, turnCancel)
		if hasQueuedPhys {
			handle.setPhysicalDir(queuedPhysID)
			deleteQueuedLivePhysicalDir(curEntry.TargetID, curEntry.RunID)
		} else {
			handle.setPhysicalDir(a.captureLiveExecutionDirIdentity(workdir, nonEmptyFSPath(nextSpec.RepoCanonicalID)))
		}

		casOK := false
		lostOwner := false
		for attempt := 0; attempt < 3; attempt++ {
			cur := hub.Target(curEntry.TargetID)
			if cur == nil || cur.ExecState != ai.ExecQueued || (curEntry.RunID != "" && cur.RunID != curEntry.RunID) {
				break
			}
			curEligible, _ := a.canLaunchManagedTargetWithPolicy(hub, cur, sess.ID, workdir, wantWritable)
			if !curEligible ||
				handle.verifyPhysicalDir() != nil ||
				!windowOwnsLiveWriteTarget(hub, a.windowID(), workdir, cur) ||
				handle.isCancelRequested() ||
				!hub.Scheduler().IsActiveHolder(slotKey, curEntry.TargetID, curEntry.RunID) {
				lostOwner = true
				break
			}
			prevVer := cur.Version
			cur.ExecState = ai.ExecRunning
			cur.Version = prevVer + 1
			cur.UpdatedAt = time.Now()
			if err := hub.UpsertTargetCASRun(cur, cur.RunID, prevVer); err == nil {
				nextSpec = cur
				casOK = true
				break
			} else if !errors.Is(err, ai.ErrVersionConflict) {
				break
			}
		}
		if lostOwner || (handle.isCancelRequested() && !casOK) {
			markWokenTargetInterruptedCAS(hub, curEntry.TargetID, curEntry.RunID)
		}
		if !casOK {
			handle.abortBeforeLaunch()
			turnCancel()
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, a, slotKey, next)
			return
		}

		// IMMEDIATELY AFTER ExecQueued -> ExecRunning CAS (and BEFORE launching
		// the backend!), re-fetch Hub state and re-verify unified launch
		// eligibility (ownership, availability, landing/cleanup, writable policy,
		// session/workdir binding, physical directory identity), active slot
		// holder, target run/state, and liveRunHandle launch gate so a takeover
		// or directory swap occurring synchronously inside the CAS Hub
		// notification can NEVER start SendPromptWait on the old window.
		latest := hub.Target(curEntry.TargetID)
		postWantWritable := sessionWantsWritable(mgr, sess, nil)
		latestEligible, _ := a.canLaunchManagedTargetWithPolicy(hub, latest, sess.ID, workdir, postWantWritable)
		canLaunch := latest != nil &&
			latest.RunID == nextSpec.RunID &&
			latest.ExecState == ai.ExecRunning &&
			latestEligible &&
			handle.verifyPhysicalDir() == nil &&
			windowOwnsLiveWriteTarget(hub, a.windowID(), workdir, latest) &&
			hub.Scheduler().IsActiveHolder(slotKey, curEntry.TargetID, curEntry.RunID) &&
			handle.beginLaunch(turnCancel)
		if !canLaunch {
			handle.abortBeforeLaunch()
			turnCancel()
			markWokenTargetInterruptedCAS(hub, curEntry.TargetID, curEntry.RunID)
			next, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, curEntry.TargetID, curEntry.RunID)
			if !ok || next == nil {
				return
			}
			dispatchWokenLiveWriteEntry(hub, nil, slotKey, next)
			return
		}

		a.launchLiveTargetAsyncWithHandle(mgr, latest, sess, latest.Provider, prompt, true, curEntry.RunID, handle, turnCtx, turnCancel, true)
		return
	}
}

// releaseWindowLiveScheduler cleans up queued Live FIFO scheduler entries owned
// by winID on window close or workspace switch and drains any active Live write
// holders until their old backend actually exits before releasing the slot.
func releaseWindowLiveScheduler(hub *ai.Hub, winID string) {
	releaseWindowLiveSchedulerWithMgr(hub, winID, nil)
}

type liveSlotMgrKey struct {
	targetID string
	runID    string
}

var (
	liveSlotMgrMu          sync.RWMutex
	liveSlotMgrs           = map[liveSlotMgrKey]*ai.Manager{}
	liveSlotWindowDraining = map[liveSlotMgrKey]bool{}
	windowHubMgrMu         sync.RWMutex
	windowHubMgrs          = map[string]*ai.Manager{}
)

func registerWindowHubMgr(winID string, mgr *ai.Manager) {
	winID = strings.TrimSpace(winID)
	if winID == "" || mgr == nil {
		return
	}
	windowHubMgrMu.Lock()
	windowHubMgrs[winID] = mgr
	windowHubMgrMu.Unlock()
}

func unregisterWindowHubMgr(winID string, expected *ai.Manager) {
	winID = strings.TrimSpace(winID)
	if winID == "" {
		return
	}
	windowHubMgrMu.Lock()
	if cur, ok := windowHubMgrs[winID]; ok && (expected == nil || cur == expected) {
		delete(windowHubMgrs, winID)
	}
	windowHubMgrMu.Unlock()
}

func lookupWindowHubMgr(winID string) *ai.Manager {
	winID = strings.TrimSpace(winID)
	if winID == "" {
		return nil
	}
	windowHubMgrMu.RLock()
	mgr := windowHubMgrs[winID]
	windowHubMgrMu.RUnlock()
	return mgr
}

func registerLiveSlotMgr(targetID, runID string, mgr *ai.Manager) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" || mgr == nil {
		return
	}
	liveSlotMgrMu.Lock()
	liveSlotMgrs[liveSlotMgrKey{targetID: targetID, runID: strings.TrimSpace(runID)}] = mgr
	liveSlotMgrMu.Unlock()
}

func unregisterLiveSlotMgr(targetID, runID string) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return
	}
	k := liveSlotMgrKey{targetID: targetID, runID: strings.TrimSpace(runID)}
	liveSlotMgrMu.Lock()
	delete(liveSlotMgrs, k)
	delete(liveSlotWindowDraining, k)
	liveSlotMgrMu.Unlock()
}

func lookupLiveSlotMgr(targetID, runID string) *ai.Manager {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return nil
	}
	liveSlotMgrMu.RLock()
	mgr := liveSlotMgrs[liveSlotMgrKey{targetID: targetID, runID: strings.TrimSpace(runID)}]
	if mgr == nil && runID != "" {
		mgr = liveSlotMgrs[liveSlotMgrKey{targetID: targetID, runID: ""}]
	}
	liveSlotMgrMu.RUnlock()
	return mgr
}

type liveRunState int

const (
	liveRunReserved liveRunState = iota
	liveRunLaunching
	liveRunCanceledBeforeLaunch
	liveRunFinished
)

// livePhysicalDirIdentity pins the physical filesystem identity (os.FileInfo
// via os.SameFile + canonical path) of a Live task's raw entry path and
// canonical workdir/repository directory at creation/admission/launch time so
// in-place directory replacement or symlink retargeting fails closed.
type livePhysicalDirIdentity struct {
	captured      bool
	rawWorkdir    string
	canonWorkdir  string
	workdirInfo   os.FileInfo
	rawRepoRoot   string
	canonRepoRoot string
	repoRootInfo  os.FileInfo
	captureErr    string
	execID        gitidentity.GitExecutionIdentity // optional shared Git execution identity (preserves detached HEAD OID)
	extraVerify   func() error                     // optional immutable Git directory/branch/HEAD verifier
}

func (id livePhysicalDirIdentity) withExecutionIdentity(execID gitidentity.GitExecutionIdentity) livePhysicalDirIdentity {
	id.execID = execID
	return id
}

func captureLivePhysicalDirIdentity(rawWorkdir, rawRepoRoot string) livePhysicalDirIdentity {
	id := livePhysicalDirIdentity{
		rawWorkdir:  nonEmptyFSPath(rawWorkdir),
		rawRepoRoot: nonEmptyFSPath(rawRepoRoot),
	}
	if id.rawWorkdir == "" {
		id.rawWorkdir = id.rawRepoRoot
	}
	if id.rawRepoRoot == "" {
		id.rawRepoRoot = id.rawWorkdir
	}
	if id.rawWorkdir == "" {
		return id
	}
	id.captured = true
	id.canonWorkdir = canonicalAgentDir(id.rawWorkdir)
	if id.canonWorkdir == "" {
		id.captureErr = "cannot resolve live workdir canonical path"
		return id
	}
	rawInfo, rawErr := os.Stat(id.rawWorkdir)
	if rawErr != nil || !rawInfo.IsDir() {
		id.captureErr = fmt.Sprintf("live workdir %q is unavailable", id.rawWorkdir)
		return id
	}
	canonInfo, canonErr := os.Stat(id.canonWorkdir)
	if canonErr != nil || !canonInfo.IsDir() || !os.SameFile(rawInfo, canonInfo) {
		id.captureErr = fmt.Sprintf("live workdir %q physical identity mismatch", id.rawWorkdir)
		return id
	}
	id.workdirInfo = canonInfo

	if id.rawRepoRoot != "" {
		id.canonRepoRoot = canonicalAgentDir(id.rawRepoRoot)
		if id.canonRepoRoot == "" {
			id.captureErr = "cannot resolve live repository canonical path"
			return id
		}
		repoRawInfo, repoRawErr := os.Stat(id.rawRepoRoot)
		if repoRawErr != nil || !repoRawInfo.IsDir() {
			id.captureErr = fmt.Sprintf("live repository %q is unavailable", id.rawRepoRoot)
			return id
		}
		repoCanonInfo, repoCanonErr := os.Stat(id.canonRepoRoot)
		if repoCanonErr != nil || !repoCanonInfo.IsDir() || !os.SameFile(repoRawInfo, repoCanonInfo) {
			id.captureErr = fmt.Sprintf("live repository %q physical identity mismatch", id.rawRepoRoot)
			return id
		}
		id.repoRootInfo = repoCanonInfo
	}
	return id
}

func (id livePhysicalDirIdentity) verify() error {
	if !id.captured {
		return nil
	}
	if id.captureErr != "" {
		return fmt.Errorf("live physical directory identity invalid: %s", id.captureErr)
	}
	if id.workdirInfo == nil || id.canonWorkdir == "" {
		return errors.New("live physical directory identity missing")
	}
	curCanonInfo, err := os.Stat(id.canonWorkdir)
	if err != nil || !curCanonInfo.IsDir() {
		return fmt.Errorf("live workdir %q is no longer accessible", id.canonWorkdir)
	}
	if !os.SameFile(id.workdirInfo, curCanonInfo) {
		return fmt.Errorf("live workdir %q was replaced by a different physical directory", id.canonWorkdir)
	}
	if resolvedCanon := canonicalAgentDir(id.canonWorkdir); resolvedCanon == "" || resolvedCanon != id.canonWorkdir {
		return fmt.Errorf("live workdir %q canonical path changed (%q -> %q)", id.canonWorkdir, id.canonWorkdir, resolvedCanon)
	}
	if id.rawWorkdir != "" && id.rawWorkdir != id.canonWorkdir {
		curRawInfo, rawErr := os.Stat(id.rawWorkdir)
		if rawErr != nil || !curRawInfo.IsDir() {
			return fmt.Errorf("live entry path %q is no longer accessible", id.rawWorkdir)
		}
		if !os.SameFile(id.workdirInfo, curRawInfo) {
			return fmt.Errorf("live entry path %q was retargeted to a different physical directory", id.rawWorkdir)
		}
		if resolvedRaw := canonicalAgentDir(id.rawWorkdir); resolvedRaw == "" || resolvedRaw != id.canonWorkdir {
			return fmt.Errorf("live entry path %q resolved path changed (%q -> %q)", id.rawWorkdir, id.canonWorkdir, resolvedRaw)
		}
	}
	if id.repoRootInfo != nil && id.canonRepoRoot != "" {
		curRepoCanonInfo, repoErr := os.Stat(id.canonRepoRoot)
		if repoErr != nil || !curRepoCanonInfo.IsDir() || !os.SameFile(id.repoRootInfo, curRepoCanonInfo) {
			return fmt.Errorf("live repository root %q physical directory changed", id.canonRepoRoot)
		}
		if resolvedRepo := canonicalAgentDir(id.canonRepoRoot); resolvedRepo == "" || resolvedRepo != id.canonRepoRoot {
			return fmt.Errorf("live repository root %q canonical path changed", id.canonRepoRoot)
		}
		if id.rawRepoRoot != "" && id.rawRepoRoot != id.canonRepoRoot {
			curRepoRawInfo, repoRawErr := os.Stat(id.rawRepoRoot)
			if repoRawErr != nil || !curRepoRawInfo.IsDir() || !os.SameFile(id.repoRootInfo, curRepoRawInfo) {
				return fmt.Errorf("live repository entry %q was retargeted", id.rawRepoRoot)
			}
			if resolvedRepoRaw := canonicalAgentDir(id.rawRepoRoot); resolvedRepoRaw == "" || resolvedRepoRaw != id.canonRepoRoot {
				return fmt.Errorf("live repository entry %q resolved path changed", id.rawRepoRoot)
			}
		}
	}
	if id.execID.Active() {
		if err := id.execID.Verify(); err != nil {
			return err
		}
	}
	if id.extraVerify != nil {
		if err := id.extraVerify(); err != nil {
			return err
		}
	}
	return nil
}

var (
	livePhysicalDirMu       sync.RWMutex
	queuedLivePhysicalDirs  = map[liveSlotMgrKey]livePhysicalDirIdentity{}
	liveSessionPhysicalDirs = map[string]livePhysicalDirIdentity{}

	turnPhysicalDirMu       sync.RWMutex
	turnPhysicalDirSeq      uint64
	turnPhysicalDirBindings = map[turnPhysicalDirKey][]turnPhysicalDirBinding{}
)

type turnPhysicalDirKey struct {
	mgr       *ai.Manager
	sessionID string
}

type turnPhysicalDirBinding struct {
	token   uint64
	id      livePhysicalDirIdentity
	onDrift func(reason string)
}

// bindTurnPhysicalDirIdentity binds a captured physical directory identity and
// optional drift callback to the exact (mgr, sessionID) active turn context.
// This allows flows whose LiveWriteScheduler lock intentionally leaves
// SessionID empty (such as plugin Live workflows) to enforce physical directory
// identity during pre-turn admission, pre-write tool checks, and post-approval
// checks without weakening window-close chat isolation.
func (a *App) bindTurnPhysicalDirIdentity(mgr *ai.Manager, sessionID string, id livePhysicalDirIdentity, onDrift func(string)) (unbind func()) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || !id.captured {
		return func() {}
	}
	if mgr == nil && a != nil {
		mgr = a.ai.mgrAtomic.Load()
	}
	key := turnPhysicalDirKey{mgr: mgr, sessionID: sid}
	turnPhysicalDirMu.Lock()
	turnPhysicalDirSeq++
	tok := turnPhysicalDirSeq
	turnPhysicalDirBindings[key] = append(turnPhysicalDirBindings[key], turnPhysicalDirBinding{
		token:   tok,
		id:      id,
		onDrift: onDrift,
	})
	turnPhysicalDirMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			turnPhysicalDirMu.Lock()
			list := turnPhysicalDirBindings[key]
			for i := range list {
				if list[i].token == tok {
					list = append(list[:i], list[i+1:]...)
					break
				}
			}
			if len(list) == 0 {
				delete(turnPhysicalDirBindings, key)
			} else {
				turnPhysicalDirBindings[key] = list
			}
			turnPhysicalDirMu.Unlock()
		})
	}
}

func lookupTurnPhysicalDirBindings(mgr *ai.Manager, sessionID string) []turnPhysicalDirBinding {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	turnPhysicalDirMu.RLock()
	defer turnPhysicalDirMu.RUnlock()
	var out []turnPhysicalDirBinding
	if mgr != nil {
		if list := turnPhysicalDirBindings[turnPhysicalDirKey{mgr: mgr, sessionID: sid}]; len(list) > 0 {
			out = append(out, list...)
		}
		if list := turnPhysicalDirBindings[turnPhysicalDirKey{mgr: nil, sessionID: sid}]; len(list) > 0 {
			out = append(out, list...)
		}
		return out
	}
	for k, list := range turnPhysicalDirBindings {
		if k.sessionID == sid && len(list) > 0 {
			out = append(out, list...)
		}
	}
	return out
}

func recordQueuedLivePhysicalDir(targetID, runID string, id livePhysicalDirIdentity) {
	tid := strings.TrimSpace(targetID)
	if tid == "" || !id.captured {
		return
	}
	k := liveSlotMgrKey{targetID: tid, runID: strings.TrimSpace(runID)}
	livePhysicalDirMu.Lock()
	queuedLivePhysicalDirs[k] = id
	livePhysicalDirMu.Unlock()
}

func lookupQueuedLivePhysicalDir(targetID, runID string) (livePhysicalDirIdentity, bool) {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	if tid == "" {
		return livePhysicalDirIdentity{}, false
	}
	livePhysicalDirMu.RLock()
	id, ok := queuedLivePhysicalDirs[liveSlotMgrKey{targetID: tid, runID: rid}]
	if !ok && rid != "" {
		id, ok = queuedLivePhysicalDirs[liveSlotMgrKey{targetID: tid, runID: ""}]
	}
	livePhysicalDirMu.RUnlock()
	return id, ok
}

func deleteQueuedLivePhysicalDir(targetID, runID string) {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	if tid == "" {
		return
	}
	livePhysicalDirMu.Lock()
	delete(queuedLivePhysicalDirs, liveSlotMgrKey{targetID: tid, runID: rid})
	if rid != "" {
		delete(queuedLivePhysicalDirs, liveSlotMgrKey{targetID: tid, runID: ""})
	}
	livePhysicalDirMu.Unlock()
}

func recordLiveSessionPhysicalDir(sessionID string, id livePhysicalDirIdentity) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || !id.captured {
		return
	}
	livePhysicalDirMu.Lock()
	liveSessionPhysicalDirs[sid] = id
	livePhysicalDirMu.Unlock()
}

func lookupLiveSessionPhysicalDir(sessionID string) (livePhysicalDirIdentity, bool) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return livePhysicalDirIdentity{}, false
	}
	livePhysicalDirMu.RLock()
	id, ok := liveSessionPhysicalDirs[sid]
	livePhysicalDirMu.RUnlock()
	return id, ok
}

func clearLiveSessionPhysicalDir(sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	livePhysicalDirMu.Lock()
	delete(liveSessionPhysicalDirs, sid)
	livePhysicalDirMu.Unlock()
}

// samePathSpelling compares two resolved paths. Live write slot keys are
// lowercased on Windows, while canonicalAgentDir keeps the on-disk case.
func samePathSpelling(goos, a, b string) bool {
	if goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func verifyQueuedLivePhysicalDir(targetID, runID, slotKey, workdir string) error {
	if queuedID, ok := lookupQueuedLivePhysicalDir(targetID, runID); ok {
		return queuedID.verify()
	}
	sk := nonEmptyFSPath(slotKey)
	wd := nonEmptyFSPath(workdir)
	if sk != "" {
		info, err := os.Stat(sk)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("queued live slot %q is unavailable", sk)
		}
		if resolved := canonicalAgentDir(sk); resolved == "" || !samePathSpelling(runtime.GOOS, resolved, sk) {
			return fmt.Errorf("queued live slot %q was replaced or retargeted (%q)", sk, resolved)
		}
		if wd != "" && wd != sk && !samePhysicalDir(wd, sk) {
			return fmt.Errorf("queued live workdir %q does not match slot %q", wd, sk)
		}
	}
	return nil
}

func verifyLivePhysicalIdentityForTarget(targetID, runID, sessionID string) error {
	if h := lookupLiveRunHandle(targetID, runID); h != nil {
		if err := h.verifyPhysicalDir(); err != nil {
			return err
		}
	}
	if queuedID, ok := lookupQueuedLivePhysicalDir(targetID, runID); ok {
		if err := queuedID.verify(); err != nil {
			return err
		}
	}
	if sid := strings.TrimSpace(sessionID); sid != "" {
		if sessID, ok := lookupLiveSessionPhysicalDir(sid); ok {
			if err := sessID.verify(); err != nil {
				return err
			}
		}
	}
	return nil
}

// liveRunHandle tracks a Live write slot lease from initial reservation
// (before Hub ReplaceTargetRun / UpsertTargetCASRun) through backend launch
// and final backend exit, keeping launch and window-close cancellation
// strictly mutually exclusive.
type liveRunHandle struct {
	mu                  sync.Mutex
	state               liveRunState
	cancelRequested     bool
	driftDrainStarted   bool
	driftReason         string
	physicalDrifted     atomic.Bool
	physicalDriftReason atomic.Value // string
	workdir             string
	targetID            string
	runID               string
	winID               string
	mgr                 *ai.Manager
	sessionID           string
	cancelFunc          context.CancelFunc
	physicalDir         livePhysicalDirIdentity
	doneCh              chan struct{}
	doneClosed          bool
}

var (
	liveRunHandleMu sync.RWMutex
	liveRunHandles  = map[liveSlotMgrKey]*liveRunHandle{}
)

func reserveLiveRunHandle(workdir, targetID, runID, winID string, mgr *ai.Manager, sessionID string, cancelFunc context.CancelFunc) *liveRunHandle {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	wd := nonEmptyFSPath(workdir)
	sid := strings.TrimSpace(sessionID)
	var physID livePhysicalDirIdentity
	if tid != "" {
		if queued, ok := lookupQueuedLivePhysicalDir(tid, rid); ok {
			physID = queued
		}
	}
	if !physID.captured && wd != "" {
		if info, err := os.Stat(wd); err == nil && info.IsDir() {
			physID = captureLivePhysicalDirIdentity(wd, wd)
		}
	}
	h := &liveRunHandle{
		state:       liveRunReserved,
		workdir:     wd,
		targetID:    tid,
		runID:       rid,
		winID:       strings.TrimSpace(winID),
		mgr:         mgr,
		sessionID:   sid,
		cancelFunc:  cancelFunc,
		physicalDir: physID,
		doneCh:      make(chan struct{}),
	}
	if tid != "" {
		k := liveSlotMgrKey{targetID: tid, runID: rid}
		liveRunHandleMu.Lock()
		liveRunHandles[k] = h
		liveRunHandleMu.Unlock()
		if mgr != nil {
			registerLiveSlotMgr(tid, rid, mgr)
		}
	}
	if sid != "" && physID.captured {
		recordLiveSessionPhysicalDir(sid, physID)
	}
	return h
}

func lookupLiveRunHandle(targetID, runID string) *liveRunHandle {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	if tid == "" {
		return nil
	}
	liveRunHandleMu.RLock()
	h := liveRunHandles[liveSlotMgrKey{targetID: tid, runID: rid}]
	if h == nil && rid != "" {
		h = liveRunHandles[liveSlotMgrKey{targetID: tid, runID: ""}]
	}
	liveRunHandleMu.RUnlock()
	return h
}

func lookupLiveRunHandleBySession(sessionID string) *liveRunHandle {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	if tid, rid, ok := lookupActiveTurnRun(sid); ok && tid != "" {
		if h := lookupLiveRunHandle(tid, rid); h != nil {
			return h
		}
	}
	liveRunHandleMu.RLock()
	var matched *liveRunHandle
	for _, h := range liveRunHandles {
		if h == nil || h.sessionID != sid {
			continue
		}
		matched = h
		break
	}
	liveRunHandleMu.RUnlock()
	return matched
}

func removeLiveRunHandle(h *liveRunHandle) {
	if h == nil || h.targetID == "" {
		return
	}
	k := liveSlotMgrKey{targetID: h.targetID, runID: h.runID}
	otherOwnsSession := false
	liveRunHandleMu.Lock()
	if cur, ok := liveRunHandles[k]; ok && cur == h {
		delete(liveRunHandles, k)
	}
	if h.sessionID != "" {
		for _, other := range liveRunHandles {
			if other != nil && other.sessionID == h.sessionID {
				otherOwnsSession = true
				break
			}
		}
	}
	liveRunHandleMu.Unlock()
	unregisterLiveSlotMgr(h.targetID, h.runID)
	deleteQueuedLivePhysicalDir(h.targetID, h.runID)
	if h.sessionID != "" && !otherOwnsSession {
		clearLiveSessionPhysicalDir(h.sessionID)
	}
}

func (h *liveRunHandle) setPhysicalDir(id livePhysicalDirIdentity) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.physicalDir = id
	sid := h.sessionID
	h.mu.Unlock()
	if sid != "" && id.captured {
		recordLiveSessionPhysicalDir(sid, id)
	}
}

func (h *liveRunHandle) getPhysicalDir() livePhysicalDirIdentity {
	if h == nil {
		return livePhysicalDirIdentity{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.physicalDir
}

func (h *liveRunHandle) verifyPhysicalDir() error {
	if h == nil {
		return nil
	}
	return h.getPhysicalDir().verify()
}

func (h *liveRunHandle) markPhysicalDrifted(reason string) {
	if h == nil {
		return
	}
	if r := strings.TrimSpace(reason); r != "" {
		h.physicalDriftReason.Store(r)
	}
	h.physicalDrifted.Store(true)
}

func (h *liveRunHandle) isPhysicalDrifted() bool {
	if h == nil {
		return false
	}
	return h.physicalDrifted.Load()
}

func (h *liveRunHandle) driftReasonText() string {
	if h == nil {
		return ""
	}
	if v, ok := h.physicalDriftReason.Load().(string); ok {
		return v
	}
	return ""
}

func (h *liveRunHandle) verifyOrDrifted() error {
	if h == nil {
		return nil
	}
	if h.isPhysicalDrifted() {
		if r := h.driftReasonText(); r != "" {
			return errors.New(r)
		}
		return errors.New("live target physical directory identity drifted")
	}
	if err := h.verifyPhysicalDir(); err != nil {
		h.markPhysicalDrifted(err.Error())
		return err
	}
	return nil
}

func (h *liveRunHandle) markDriftDrainStarted(reason string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.driftReason == "" && reason != "" {
		h.driftReason = reason
	}
	if h.driftDrainStarted {
		return false
	}
	h.driftDrainStarted = true
	return true
}

// captureLivePhysicalDirIdentity snapshots the physical directory identity
// (raw entry path, canonical path, and os.FileInfo for os.SameFile verification)
// for a Live target workdir and repository root.
func (a *App) captureLivePhysicalDirIdentity(rawWorkdir, rawRepoRoot string) livePhysicalDirIdentity {
	return captureLivePhysicalDirIdentity(rawWorkdir, rawRepoRoot)
}

// captureLiveExecutionDirIdentity captures physical directory identity and,
// when rawWorkdir is on a detached Git HEAD, freezes its exact detached HEAD
// commit OID via gitidentity.GitExecutionIdentity so detached checkout drift
// fails closed across Live turns and reviews.
func (a *App) captureLiveExecutionDirIdentity(rawWorkdir, rawRepoRoot string) livePhysicalDirIdentity {
	id := captureLivePhysicalDirIdentity(rawWorkdir, rawRepoRoot)
	if !id.captured || id.captureErr != "" {
		return id
	}
	if execID, err := gitidentity.CaptureExecutionIdentity(id.rawWorkdir, gitidentity.StageExecution, false); err == nil && execID.Active() && execID.IsDetached() {
		id = id.withExecutionIdentity(execID)
	}
	return id
}

// bindLivePhysicalDirIdentity attaches a captured livePhysicalDirIdentity to
// the active liveRunHandle (when present) and session registry so pre-write,
// post-approval, and post-run checks verify against the exact launch-time
// physical directory.
func (a *App) bindLivePhysicalDirIdentity(sessionID, targetID, runID string, id livePhysicalDirIdentity) {
	if !id.captured {
		return
	}
	if tid := strings.TrimSpace(targetID); tid != "" {
		if h := lookupLiveRunHandle(tid, runID); h != nil {
			h.setPhysicalDir(id)
		}
	}
	if sid := strings.TrimSpace(sessionID); sid != "" {
		if h := lookupLiveRunHandleBySession(sid); h != nil {
			h.setPhysicalDir(id)
		}
		recordLiveSessionPhysicalDir(sid, id)
	}
}

// verifyLiveTargetPhysicalIdentity verifies that the active Live target for
// sessionID still resolves to the exact physical directory (via os.SameFile
// and canonical path equality) captured when the Live task was admitted/launched.
func (a *App) verifyLiveTargetPhysicalIdentity(sessionID string) error {
	var curMgr *ai.Manager
	if a != nil {
		curMgr = a.ai.mgrAtomic.Load()
		if curMgr == nil {
			curMgr = a.ai.mgr
		}
	}
	return a.verifyLiveTargetPhysicalIdentityForMgr(curMgr, sessionID)
}

func (a *App) verifyLiveTargetPhysicalIdentityForMgr(mgr *ai.Manager, sessionID string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	curMgr := mgr
	if curMgr == nil && a != nil {
		curMgr = a.ai.mgrAtomic.Load()
		if curMgr == nil {
			curMgr = a.ai.mgr
		}
	}
	for _, binding := range lookupTurnPhysicalDirBindings(curMgr, sid) {
		if err := binding.id.verify(); err != nil {
			return err
		}
	}
	var (
		id       livePhysicalDirIdentity
		targetID string
	)
	if h := lookupLiveRunHandleBySession(sid); h != nil {
		if h.isPhysicalDrifted() {
			return h.verifyOrDrifted()
		}
		id = h.getPhysicalDir()
		targetID = h.targetID
	}
	if !id.captured {
		if stored, ok := lookupLiveSessionPhysicalDir(sid); ok {
			id = stored
		}
	}
	if !id.captured {
		return nil
	}
	if err := id.verify(); err != nil {
		return err
	}
	if a != nil {
		if hub := a.appHub(); hub != nil {
			if targetID == "" {
				if tid, _, ok := lookupActiveTurnRun(sid); ok {
					targetID = tid
				}
			}
			if targetID != "" {
				if spec := hub.Target(targetID); spec != nil && spec.Location == ai.LocationLive {
					if wd := nonEmptyFSPath(spec.Workdir); wd != "" && id.workdirInfo != nil {
						if info, err := os.Stat(wd); err != nil || !info.IsDir() || !os.SameFile(id.workdirInfo, info) {
							return fmt.Errorf("live target workdir %q no longer matches launch physical directory", wd)
						}
					}
					if repo := nonEmptyFSPath(spec.RepoCanonicalID); repo != "" && id.repoRootInfo != nil {
						if info, err := os.Stat(repo); err != nil || !info.IsDir() || !os.SameFile(id.repoRootInfo, info) {
							return fmt.Errorf("live target repository %q no longer matches launch physical directory", repo)
						}
					}
				}
			}
		}
	}
	return nil
}

// interruptLiveTargetOnPhysicalDrift fails closed when a Live target's physical
// directory has been swapped or retargeted: cancels the active live handle and
// backend turn, marks the Hub target ExecInterrupted, and releases the exact
// acquired LiveWriteScheduler slot key cleanly without disturbing peer slots.
func (a *App) interruptLiveTargetOnPhysicalDrift(sessionID, reason string) {
	var curMgr *ai.Manager
	if a != nil {
		curMgr = a.ai.mgrAtomic.Load()
		if curMgr == nil {
			curMgr = a.ai.mgr
		}
	}
	a.interruptLiveTargetOnPhysicalDriftForMgr(curMgr, sessionID, reason)
}

func (a *App) interruptLiveTargetOnPhysicalDriftForMgr(originMgr *ai.Manager, sessionID, reason string) {
	sid := strings.TrimSpace(sessionID)
	if a == nil && sid == "" {
		return
	}
	var (
		hub *ai.Hub
		mgr *ai.Manager
	)
	if a != nil {
		hub = a.appHub()
		mgr = originMgr
		if mgr == nil {
			mgr = a.ai.mgrAtomic.Load()
			if mgr == nil {
				mgr = a.ai.mgr
			}
		}
	}

	// Notify any per-turn physical directory bindings (e.g. plugin Live workflows
	// whose scheduler entry leaves SessionID empty) before canceling the manager turn.
	if sid != "" {
		for _, binding := range lookupTurnPhysicalDirBindings(mgr, sid) {
			if binding.onDrift != nil {
				binding.onDrift(reason)
			}
		}
	}

	h := lookupLiveRunHandleBySession(sid)
	var targetID, runID, slotKey string
	if h != nil {
		// Record drift BEFORE canceling ctx/mgr so any goroutine waking on ctx.Done()
		// immediately observes isPhysicalDrifted()==true and publishes ExecInterrupted
		// rather than racing into ExecStopping or ExecCanceled.
		h.markPhysicalDrifted(reason)
		targetID = h.targetID
		runID = h.runID
		slotKey = nonEmptyFSPath(h.workdir)
		if mgr == nil {
			mgr = h.mgr
		}
	}
	if targetID == "" && sid != "" {
		if tid, rid, ok := lookupActiveTurnRun(sid); ok {
			targetID = tid
			if runID == "" {
				runID = rid
			}
		}
	}
	if targetID == "" && hub != nil && mgr != nil && sid != "" {
		if snap, ok := mgr.SessionSnapshot(sid); ok {
			targetID = strings.TrimSpace(snap.TargetID)
		}
	}
	if hub != nil && targetID != "" {
		if spec := hub.Target(targetID); spec != nil {
			if runID == "" {
				runID = spec.RunID
			}
			if slotKey == "" {
				slotKey = nonEmptyFSPath(spec.Workdir)
			}
			if slotKey == "" {
				slotKey = nonEmptyFSPath(spec.RepoCanonicalID)
			}
		}
	}

	if h != nil {
		canceledPreLaunch, doneCh, handleMgr, handleSessID := h.requestCancel()
		if handleMgr != nil {
			mgr = handleMgr
		}
		if handleSessID != "" {
			sid = handleSessID
		}
		if a != nil && targetID != "" {
			a.cancelAgentOp("live:" + targetID)
		}
		if mgr != nil && sid != "" {
			mgr.Cancel(sid)
		}
		markLiveHolderInterruptedCAS(hub, targetID, runID)
		if canceledPreLaunch {
			if hub != nil && slotKey != "" && targetID != "" {
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, runID); ok && nextEntry != nil {
					eCopy := *nextEntry
					go dispatchWokenLiveWriteEntry(hub, nil, slotKey, &eCopy)
				}
			}
		} else if h.markDriftDrainStarted(reason) {
			waitDone := doneCh
			waitMgr := mgr
			waitSessID := sid
			waitHub := hub
			waitSlotKey := slotKey
			waitTargetID := targetID
			waitRunID := runID
			go func() {
				if waitDone != nil {
					<-waitDone
				}
				if waitMgr != nil && waitSessID != "" {
					<-waitMgr.SessionExitChan(waitSessID)
				}
				markLiveHolderInterruptedCAS(waitHub, waitTargetID, waitRunID)
				if waitHub != nil && waitSlotKey != "" && waitTargetID != "" {
					if nextEntry, ok := waitHub.Scheduler().CompleteRunAndTakeNext(waitSlotKey, waitTargetID, waitRunID); ok && nextEntry != nil {
						eCopy := *nextEntry
						dispatchWokenLiveWriteEntry(waitHub, nil, waitSlotKey, &eCopy)
					}
				}
			}()
		}
	} else {
		if a != nil && targetID != "" {
			a.cancelAgentOp("live:" + targetID)
		}
		if mgr != nil && sid != "" {
			mgr.Cancel(sid)
		}
		markLiveHolderInterruptedCAS(hub, targetID, runID)
		if hub != nil && slotKey != "" && targetID != "" {
			if mgr != nil && sid != "" {
				exitCh := mgr.SessionExitChan(sid)
				select {
				case <-exitCh:
					if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, runID); ok && nextEntry != nil {
						eCopy := *nextEntry
						go dispatchWokenLiveWriteEntry(hub, nil, slotKey, &eCopy)
					}
				default:
					waitHub := hub
					waitSlotKey := slotKey
					waitTargetID := targetID
					waitRunID := runID
					go func() {
						<-exitCh
						markLiveHolderInterruptedCAS(waitHub, waitTargetID, waitRunID)
						if nextEntry, ok := waitHub.Scheduler().CompleteRunAndTakeNext(waitSlotKey, waitTargetID, waitRunID); ok && nextEntry != nil {
							eCopy := *nextEntry
							dispatchWokenLiveWriteEntry(waitHub, nil, waitSlotKey, &eCopy)
						}
					}()
				}
			} else {
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(slotKey, targetID, runID); ok && nextEntry != nil {
					eCopy := *nextEntry
					go dispatchWokenLiveWriteEntry(hub, nil, slotKey, &eCopy)
				}
			}
		}
	}

	if a != nil && !a.winClosed.Load() {
		msg := strings.TrimSpace(reason)
		if msg == "" {
			msg = a.tr("Live 目标物理目录身份已变更，任务已中止并释放写入槽位。", "Live target physical directory identity changed; task interrupted and write slot released.")
		}
		a.postUI(func() {
			if a.winClosed.Load() {
				return
			}
			a.statusMsg = msg
			a.ai.sessionsDirty.Store(true)
			a.notifyToast(a.tr("Live 目录身份漂移", "Live Directory Identity Drift"), msg, "warning")
		})
	}
}

func (h *liveRunHandle) closeDoneLocked() {
	if !h.doneClosed {
		h.doneClosed = true
		close(h.doneCh)
	}
}

func (h *liveRunHandle) beginLaunch(cancelFunc context.CancelFunc) bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != liveRunReserved || h.cancelRequested {
		return false
	}
	h.state = liveRunLaunching
	if cancelFunc != nil {
		h.cancelFunc = cancelFunc
	}
	return true
}

func (h *liveRunHandle) abortBeforeLaunch() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.state == liveRunReserved {
		h.state = liveRunCanceledBeforeLaunch
	}
	h.closeDoneLocked()
	h.mu.Unlock()
	removeLiveRunHandle(h)
}

func (h *liveRunHandle) finish() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.state = liveRunFinished
	h.closeDoneLocked()
	h.mu.Unlock()
	removeLiveRunHandle(h)
}

func (h *liveRunHandle) isCancelRequested() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelRequested || h.state == liveRunCanceledBeforeLaunch
}

func (h *liveRunHandle) requestCancel() (canceledPreLaunch bool, doneCh <-chan struct{}, mgr *ai.Manager, sessionID string) {
	if h == nil {
		ch := make(chan struct{})
		close(ch)
		return true, ch, nil, ""
	}
	var cancelFn context.CancelFunc
	h.mu.Lock()
	h.cancelRequested = true
	cancelFn = h.cancelFunc
	mgr = h.mgr
	sessionID = h.sessionID
	doneCh = h.doneCh
	switch h.state {
	case liveRunReserved:
		h.state = liveRunCanceledBeforeLaunch
		h.closeDoneLocked()
		canceledPreLaunch = true
	case liveRunLaunching:
		canceledPreLaunch = false
	default:
		h.closeDoneLocked()
		canceledPreLaunch = true
	}
	h.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	if canceledPreLaunch {
		removeLiveRunHandle(h)
	}
	return canceledPreLaunch, doneCh, mgr, sessionID
}

// canLaunchManagedTargetWithPolicy enforces unified launch eligibility right
// before starting or continuing any managed AI turn (initial launch, resume,
// FIFO woken head, auto-wake delivery, manual delivery confirmation, or inline
// queued follow-up): window liveness, dual-root ownership, availability,
// canLaunchManagedTargetWithPolicy enforces unified launch eligibility right
// before starting or continuing any managed AI turn (initial launch, resume,
// FIFO woken head, auto-wake delivery, manual delivery confirmation, delegated
// child launch, or inline queued follow-up): window liveness, dual-root
// ownership, availability, cleanup/landing state, legacy worktree identity,
// session/Hub/disk worktree alignment, workdir consistency, and writable
// permission.
func (a *App) canLaunchManagedTargetWithPolicy(hub *ai.Hub, spec *ai.TargetSpec, sessID string, expectedWorkdir string, wantWritable bool) (bool, string) {
	if a == nil || a.winClosed.Load() {
		return false, "window_closing"
	}
	if hub == nil || spec == nil {
		return false, "target_unavailable"
	}
	if ai.HasPendingRebindTx(spec) {
		return false, "rebind_in_progress"
	}
	winID := strings.TrimSpace(a.windowID())
	if winID == "" {
		return false, "window_closing"
	}
	if ai.EffectiveDeleteAccess(hub, spec, winID) != ai.AccessManage {
		return false, "window_ownership_lost"
	}
	if spec.Availability != "" && spec.Availability != ai.AvailAvailable {
		return false, "target_unavailable"
	}
	if spec.CleanupState != "" && spec.CleanupState != ai.CleanupNone {
		return false, "target_cleanup_active"
	}
	if spec.LandState != "" && spec.LandState != ai.LandNone {
		return false, "target_landed"
	}
	if wantWritable && spec.Permission == ai.PermReadOnly {
		return false, "target_read_only"
	}
	if spec.Location == ai.LocationWorktree && ai.IsLegacyUnstampedWorktreeTarget(spec) {
		return false, "legacy_unstamped_worktree"
	}
	sid := strings.TrimSpace(sessID)
	if sid != "" && strings.TrimSpace(spec.SessionID) != "" && strings.TrimSpace(spec.SessionID) != sid {
		return false, "session_mismatch"
	}
	workdir := nonEmptyWorktreePath(spec.Workdir)
	if workdir == "" {
		workdir = nonEmptyWorktreePath(spec.RepoCanonicalID)
	}
	if expWD := nonEmptyWorktreePath(expectedWorkdir); expWD != "" && workdir != "" && !sameWorktreeDir(expWD, workdir) {
		return false, "workdir_mismatch"
	}
	if spec.Location == ai.LocationWorktree && wantWritable {
		if sid != "" {
			if mgr := a.ai.mgrAtomic.Load(); mgr != nil {
				snap, ok := mgr.SessionSnapshot(sid)
				if !ok {
					return false, "session_unavailable"
				}
				if ai.IsLegacyUnstampedWorktreeSession(&snap) {
					return false, "legacy_unstamped_worktree"
				}
				specInst := strings.TrimSpace(spec.WorktreeInstanceID)
				sessInst := strings.TrimSpace(snap.BoundWorktreeInstanceID)
				if sessInst != "" && specInst != sessInst {
					return false, "worktree_instance_mismatch"
				}
				if snap.BoundIsWorktree && sessInst == "" {
					return false, "legacy_unstamped_worktree"
				}
				if nonEmptyWorktreePath(snap.BoundWorktreeGitDir) != "" && nonEmptyWorktreePath(spec.WorktreeGitDir) != "" &&
					!sameWorktreeDir(snap.BoundWorktreeGitDir, spec.WorktreeGitDir) {
					return false, "worktree_gitdir_mismatch"
				}
				if nonEmptyWorktreePath(snap.BoundWorkdir) != "" && nonEmptyWorktreePath(spec.Workdir) != "" &&
					!sameWorktreeDir(snap.BoundWorkdir, spec.Workdir) {
					return false, "workdir_mismatch"
				}
				if strings.TrimSpace(snap.BoundWorktreeBranch) != "" && strings.TrimSpace(spec.Branch) != "" &&
					strings.TrimSpace(snap.BoundWorktreeBranch) != strings.TrimSpace(spec.Branch) {
					return false, "worktree_branch_mismatch"
				}
				if spec.WorktreeDetached != snap.BoundWorktreeDetached {
					return false, "worktree_branch_mismatch"
				}
				if nonEmptyWorktreePath(snap.BoundRepoRoot) != "" && nonEmptyWorktreePath(spec.RepoCanonicalID) != "" &&
					!sameWorktreeDir(snap.BoundRepoRoot, spec.RepoCanonicalID) {
					return false, "repo_mismatch"
				}
			}
		}
		if workdir != "" && strings.TrimSpace(spec.WorktreeInstanceID) != "" {
			hasGitOnDisk := false
			if nonEmptyWorktreePath(spec.WorktreeGitDir) != "" {
				if _, statErr := os.Stat(spec.WorktreeGitDir); statErr == nil {
					hasGitOnDisk = true
				}
			}
			if !hasGitOnDisk {
				if _, statErr := os.Stat(joinRawWorktreePath(workdir, ".git")); statErr == nil {
					hasGitOnDisk = true
				}
			}
			if hasGitOnDisk {
				if _, _, _, err := ai.VerifyWorktreeInstanceFull(
					workdir,
					spec.RepoCanonicalID,
					spec.WorktreeGitDir,
					spec.WorktreeInstanceID,
					spec.Branch,
					spec.WorktreeDetached,
				); err != nil {
					return false, "worktree_identity_mismatch"
				}
			}
		}
	}
	if spec.Location == ai.LocationLive {
		if verifyLivePhysicalIdentityForTarget(spec.TargetID, spec.RunID, sid) != nil {
			return false, "live_dir_identity_mismatch"
		}
		if wantWritable && !windowOwnsLiveWriteTarget(hub, winID, workdir, spec) {
			return false, "window_ownership_lost"
		}
	}
	return true, ""
}

// sessionWantsWritable reports whether sess intends to perform writable agent
// work (matching !ForceReadOnly && Mode != ModeAsk && Mode != ModePlan),
// reading safely via mgr.SessionSnapshot when available.
func sessionWantsWritable(mgr *ai.Manager, sess *ai.Session, fallbackSpec *ai.TargetSpec) bool {
	if mgr != nil && sess != nil && strings.TrimSpace(sess.ID) != "" {
		if snap, ok := mgr.SessionSnapshot(sess.ID); ok {
			return !snap.ForceReadOnly && snap.Mode != ai.ModeAsk && snap.Mode != ai.ModePlan
		}
	}
	if sess != nil {
		return !sess.ForceReadOnly && sess.Mode != ai.ModeAsk && sess.Mode != ai.ModePlan
	}
	if fallbackSpec != nil {
		return fallbackSpec.Permission != ai.PermReadOnly
	}
	return true
}

// canLaunchManagedTarget enforces unified dual-root ownership, availability,
// landing/cleanup state, and liveness verification right before launching any
// managed AI turn.
func (a *App) canLaunchManagedTarget(hub *ai.Hub, spec *ai.TargetSpec) bool {
	ok, _ := a.canLaunchManagedTargetWithPolicy(hub, spec, "", "", spec != nil && spec.Permission != ai.PermReadOnly)
	return ok
}

type activeTurnRunBinding struct {
	targetID string
	runID    string
}

var (
	activeTurnRunsMu sync.RWMutex
	activeTurnRuns   = map[string]activeTurnRunBinding{}
)

func registerActiveTurnRun(sessionID, targetID, runID string) {
	sid := strings.TrimSpace(sessionID)
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	if sid == "" || rid == "" {
		return
	}
	activeTurnRunsMu.Lock()
	activeTurnRuns[sid] = activeTurnRunBinding{targetID: tid, runID: rid}
	activeTurnRunsMu.Unlock()
}

func unregisterActiveTurnRun(sessionID, expectedRunID string) {
	sid := strings.TrimSpace(sessionID)
	rid := strings.TrimSpace(expectedRunID)
	if sid == "" {
		return
	}
	activeTurnRunsMu.Lock()
	if cur, ok := activeTurnRuns[sid]; ok && (rid == "" || cur.runID == rid) {
		delete(activeTurnRuns, sid)
	}
	activeTurnRunsMu.Unlock()
}

func lookupActiveTurnRun(sessionID string) (targetID, runID string, ok bool) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return "", "", false
	}
	activeTurnRunsMu.RLock()
	b, exists := activeTurnRuns[sid]
	activeTurnRunsMu.RUnlock()
	return b.targetID, b.runID, exists
}

// mergeConfirmedReconfirmAttachments merges explicitly confirmed attachments
func contextAttachmentSamePayload(a, b ai.ContextAttachment) bool {
	normPath := func(raw string) string {
		p := nonEmptyFSPath(raw)
		if p == "" {
			return ""
		}
		return safeCleanWorktreePath(p)
	}
	if a.Kind != b.Kind || a.StartLine != b.StartLine || a.EndLine != b.EndLine ||
		a.Content != b.Content || a.PathOnly != b.PathOnly || a.Truncated != b.Truncated ||
		a.MimeType != b.MimeType || a.DataBase64 != b.DataBase64 {
		return false
	}
	if normPath(a.Path) != normPath(b.Path) {
		return false
	}
	if normPath(a.ImagePath) != normPath(b.ImagePath) {
		return false
	}
	return true
}

// mergeConfirmedReconfirmAttachmentsTracked merges src into dst while returning:
//   - merged: resulting attachment list in the composer
//   - added:  exact post-merge attachment structs appended by this recovery
//     (including any label-renamed entries such as "file.go (已确认恢复)")
//   - dedup:  source attachments whose exact payload was already present in dst
//     (shared/owned by existing composer state; must NOT be stripped from dst)
func mergeConfirmedReconfirmAttachmentsTracked(dst []ai.ContextAttachment, src []ai.ContextAttachment) (merged []ai.ContextAttachment, added []ai.ContextAttachment, dedup []ai.ContextAttachment, ok bool) {
	out := make([]ai.ContextAttachment, len(dst))
	copy(out, dst)
	normPath := func(raw string) string {
		p := nonEmptyFSPath(raw)
		if p == "" {
			return ""
		}
		return safeCleanWorktreePath(p)
	}
	for _, att := range src {
		alreadyPresent := false
		labelCollides := false
		pathCollides := false
		attPath := normPath(att.Path)
		attImgPath := normPath(att.ImagePath)
		for _, existing := range out {
			if contextAttachmentSamePayload(existing, att) {
				alreadyPresent = true
				break
			}
			if strings.TrimSpace(existing.Label) != "" && strings.TrimSpace(existing.Label) == strings.TrimSpace(att.Label) {
				labelCollides = true
			}
			if attPath != "" && normPath(existing.Path) == attPath {
				pathCollides = true
			}
			if attImgPath != "" && normPath(existing.ImagePath) == attImgPath {
				pathCollides = true
			}
		}
		if alreadyPresent {
			dedup = append(dedup, att)
			continue
		}
		cloned := att
		if (labelCollides || pathCollides) && !strings.Contains(cloned.Label, "已确认恢复") {
			baseLbl := strings.TrimSpace(cloned.Label)
			if baseLbl == "" {
				baseLbl = strings.TrimSpace(cloned.Path)
			}
			if baseLbl == "" {
				baseLbl = strings.TrimSpace(cloned.ImagePath)
			}
			if baseLbl != "" {
				cloned.Label = baseLbl + " (已确认恢复)"
			} else {
				cloned.Label = "已确认恢复"
			}
		}
		out = append(out, cloned)
		added = append(added, cloned)
	}
	// Verify every source attachment is genuinely represented in out.
	for _, att := range src {
		found := false
		for _, existing := range out {
			if contextAttachmentSamePayload(existing, att) {
				found = true
				break
			}
		}
		if !found {
			return dst, nil, nil, false
		}
	}
	return out, added, dedup, true
}

// from a recovered PendingReconfirmEntry into dst without dropping distinct
// content that shares the same path or label. Identical content is deduplicated;
// distinct content at the same path/label is preserved as a separate entry
// annotated with a recovery source label.
func mergeConfirmedReconfirmAttachments(dst []ai.ContextAttachment, src []ai.ContextAttachment) ([]ai.ContextAttachment, bool) {
	merged, _, _, ok := mergeConfirmedReconfirmAttachmentsTracked(dst, src)
	return merged, ok
}

type liveVerifyOpKey struct {
	targetID string
	opID     string
}

var (
	liveVerifyOpMu   sync.RWMutex
	liveVerifyOps    = map[liveVerifyOpKey]context.Context{}
	liveVerifyOpRuns = map[liveVerifyOpKey]string{}
	exitedVerifyOps  = map[liveVerifyOpKey]string{}
)

func registerLiveVerifyOp(targetID, opID string, ctx context.Context) {
	registerLiveVerifyOpForRun(targetID, "", opID, ctx)
}

func registerLiveVerifyOpForRun(targetID, runID, opID string, ctx context.Context) {
	tid := strings.TrimSpace(targetID)
	oid := strings.TrimSpace(opID)
	rid := strings.TrimSpace(runID)
	if tid == "" || oid == "" || ctx == nil {
		return
	}
	k := liveVerifyOpKey{targetID: tid, opID: oid}
	liveVerifyOpMu.Lock()
	delete(exitedVerifyOps, k)
	liveVerifyOps[k] = ctx
	liveVerifyOpRuns[k] = rid
	liveVerifyOpMu.Unlock()
}

func unregisterLiveVerifyOp(targetID, opID string) {
	tid := strings.TrimSpace(targetID)
	oid := strings.TrimSpace(opID)
	if tid == "" || oid == "" {
		return
	}
	k := liveVerifyOpKey{targetID: tid, opID: oid}
	liveVerifyOpMu.Lock()
	runID, hadRun := liveVerifyOpRuns[k]
	_, hadLive := liveVerifyOps[k]
	delete(liveVerifyOps, k)
	delete(liveVerifyOpRuns, k)
	if hadLive || hadRun {
		exitedVerifyOps[k] = runID
	}
	liveVerifyOpMu.Unlock()
}

func markVerifyOpExited(targetID, runID, opID string) {
	tid := strings.TrimSpace(targetID)
	oid := strings.TrimSpace(opID)
	if tid == "" || oid == "" {
		return
	}
	k := liveVerifyOpKey{targetID: tid, opID: oid}
	liveVerifyOpMu.Lock()
	delete(liveVerifyOps, k)
	delete(liveVerifyOpRuns, k)
	exitedVerifyOps[k] = strings.TrimSpace(runID)
	liveVerifyOpMu.Unlock()
}

func isVerifyOpExited(targetID, runID, opID string) bool {
	tid := strings.TrimSpace(targetID)
	oid := strings.TrimSpace(opID)
	if tid == "" || oid == "" {
		return false
	}
	k := liveVerifyOpKey{targetID: tid, opID: oid}
	liveVerifyOpMu.RLock()
	recordedRun, ok := exitedVerifyOps[k]
	_, stillLive := liveVerifyOps[k]
	liveVerifyOpMu.RUnlock()
	if !ok || stillLive {
		return false
	}
	return recordedRun == "" || strings.TrimSpace(runID) == "" || recordedRun == strings.TrimSpace(runID)
}

func clearExitedVerifyOp(targetID, opID string) {
	tid := strings.TrimSpace(targetID)
	oid := strings.TrimSpace(opID)
	if tid == "" || oid == "" {
		return
	}
	liveVerifyOpMu.Lock()
	delete(exitedVerifyOps, liveVerifyOpKey{targetID: tid, opID: oid})
	liveVerifyOpMu.Unlock()
}

func clearExitedVerifyOpIfRun(targetID, runID, opID string) {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)
	oid := strings.TrimSpace(opID)
	if tid == "" || oid == "" {
		return
	}
	k := liveVerifyOpKey{targetID: tid, opID: oid}
	liveVerifyOpMu.Lock()
	if recordedRun, ok := exitedVerifyOps[k]; ok && (recordedRun == rid || rid == "" || recordedRun == "") {
		delete(exitedVerifyOps, k)
	}
	liveVerifyOpMu.Unlock()
}

// reclaimExitedVerifyOp self-heals a Hub target stuck in VerifyVerifying after
// a transient final-save disk error once the verification worker has exited and
// Hub persistence is healthy again. It only reclaims opIDs known to have exited
// in this process, never disturbing a freshly launched verification op.
func reclaimExitedVerifyOp(hub *ai.Hub, targetID string) *ai.TargetSpec {
	if hub == nil || strings.TrimSpace(targetID) == "" {
		return nil
	}
	tid := strings.TrimSpace(targetID)
	for attempt := 0; attempt < 3; attempt++ {
		cur := hub.Target(tid)
		if cur == nil || cur.VerifyState != ai.VerifyVerifying || strings.TrimSpace(cur.ActiveVerifyOpID) == "" {
			return cur
		}
		opID := strings.TrimSpace(cur.ActiveVerifyOpID)
		if isLiveVerifyOpAlive(tid, opID) || !isVerifyOpExited(tid, cur.RunID, opID) {
			return cur
		}
		prevVer := cur.Version
		repaired := cur.Clone()
		repaired.InvalidateVerification()
		repaired.Version = prevVer + 1
		repaired.UpdatedAt = time.Now()
		err := hub.UpsertTargetCASRun(repaired, cur.RunID, prevVer)
		if err == nil {
			clearExitedVerifyOpIfRun(tid, cur.RunID, opID)
			return hub.Target(tid)
		}
		if !errors.Is(err, ai.ErrVersionConflict) {
			return hub.Target(tid)
		}
	}
	return hub.Target(tid)
}

// isLiveVerifyOpAlive reports whether opID still has an active, uncanceled
// verification worker registered for targetID.
func isLiveVerifyOpAlive(targetID, opID string) bool {
	tid := strings.TrimSpace(targetID)
	oid := strings.TrimSpace(opID)
	if tid == "" || oid == "" {
		return false
	}
	liveVerifyOpMu.RLock()
	ctx, ok := liveVerifyOps[liveVerifyOpKey{targetID: tid, opID: oid}]
	liveVerifyOpMu.RUnlock()
	if !ok || ctx == nil {
		return false
	}
	return ctx.Err() == nil
}

var rebindTxSeq atomic.Uint64

// nonEmptyFSPath preserves raw filesystem paths (including legitimate
// leading/trailing spaces such as ".../project ") while treating empty or
// non-existent whitespace-only strings as empty.
func nonEmptyFSPath(p string) string {
	return nonEmptyWorktreePath(p)
}

// canonicalAgentDir resolves a filesystem directory path to its canonical
// physical path via git.CanonicalPath without trimming significant whitespace
// or lexically collapsing "<symlink>/..".
func canonicalAgentDir(p string) string {
	raw := nonEmptyFSPath(p)
	if raw == "" {
		return ""
	}
	if canon := git.CanonicalPath(raw); canon != "" {
		return canon
	}
	return safeCleanWorktreePath(raw)
}

func samePhysicalDir(a, b string) bool {
	ra, rb := nonEmptyFSPath(a), nonEmptyFSPath(b)
	if ra == "" || rb == "" {
		return false
	}
	ia, errA := os.Stat(ra)
	ib, errB := os.Stat(rb)
	return errA == nil && errB == nil && ia.IsDir() && ib.IsDir() && os.SameFile(ia, ib)
}

func dirWithinOrSamePhysicalDir(rootDir, candidateDir string) bool {
	if samePhysicalDir(rootDir, candidateDir) {
		return true
	}
	rootInfo, rootErr := os.Stat(nonEmptyFSPath(rootDir))
	candPath := canonicalAgentDir(candidateDir)
	if rootErr != nil || !rootInfo.IsDir() || candPath == "" {
		return false
	}
	cur := candPath
	for {
		if info, err := os.Stat(cur); err == nil && info.IsDir() && os.SameFile(rootInfo, info) {
			return true
		}
		parent, _, ok := splitRawWorktreePathLast(cur)
		if !ok || parent == cur {
			return false
		}
		cur = parent
	}
}

func gitShortSHA(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// gitTopLevelRawInDir queries Git's top-level worktree path directly via -C dir
// while stripping ONLY trailing CR/LF so directory names with significant
// trailing whitespace (such as ".../project ") are preserved verbatim.
func gitTopLevelRawInDir(ctx context.Context, dir string) (string, bool) {
	raw := nonEmptyFSPath(dir)
	if raw == "" {
		return "", false
	}
	out, err := runGitCaptureInDir(ctx, raw, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", false
	}
	top := strings.TrimRight(out, "\r\n")
	if nonEmptyFSPath(top) == "" {
		return "", false
	}
	return top, true
}

func gitIsRepoInDir(ctx context.Context, dir string) bool {
	raw := nonEmptyFSPath(dir)
	if raw == "" {
		return false
	}
	out, err := runGitCaptureInDir(ctx, raw, "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(out) == "true"
}

// gitStatusInDir queries Git status directly in dir using `git -C dir` without
// trimming dir or the repository's top-level path, avoiding trailing-space
// redirection onto sibling directories.
func gitStatusInDir(ctx context.Context, dir string) git.StatusSnapshot {
	snap := git.StatusSnapshot{Ignored: make(map[string]bool)}
	raw := nonEmptyFSPath(dir)
	if raw == "" {
		return snap
	}
	out, err := runGitCaptureInDir(ctx, raw, "status", "--porcelain=v2", "--branch", "--ignored=matching")
	if err != nil {
		if gitIsRepoInDir(ctx, raw) {
			snap.IsRepo = true
		}
		return snap
	}
	snap.IsRepo = true
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "# branch.oid "):
			oid := strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			if oid != "" && oid != "(initial)" {
				snap.HeadSHA = gitShortSHA(oid)
			}
		case strings.HasPrefix(line, "# branch.head "):
			snap.Branch = strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
		case strings.HasPrefix(line, "# branch.upstream "):
			snap.Upstream = strings.TrimSpace(strings.TrimPrefix(line, "# branch.upstream "))
		case strings.HasPrefix(line, "# branch.ab "):
			fields := strings.Fields(strings.TrimPrefix(line, "# branch.ab "))
			for _, f := range fields {
				if strings.HasPrefix(f, "+") {
					snap.Ahead, _ = strconv.Atoi(strings.TrimPrefix(f, "+"))
				} else if strings.HasPrefix(f, "-") {
					snap.Behind, _ = strconv.Atoi(strings.TrimPrefix(f, "-"))
				}
			}
		case strings.HasPrefix(line, "u "):
			parts := strings.SplitN(line, " ", 11)
			if len(parts) == 11 {
				snap.Merging = true
				snap.Conflicts = append(snap.Conflicts, git.FileStatus{
					RelPath:  filepath.ToSlash(parts[10]),
					Code:     "U",
					Conflict: true,
				})
			}
		case strings.HasPrefix(line, "1 "):
			parts := strings.SplitN(line, " ", 9)
			if len(parts) == 9 {
				xy := parts[1]
				p := filepath.ToSlash(parts[8])
				if len(xy) >= 2 {
					if xy[0] != '.' {
						snap.Staged = append(snap.Staged, git.FileStatus{RelPath: p, Code: string(xy[0]), Staged: true})
					}
					if xy[1] != '.' {
						snap.Unstaged = append(snap.Unstaged, git.FileStatus{RelPath: p, Code: string(xy[1]), Unstaged: true})
					}
				}
			}
		case strings.HasPrefix(line, "2 "):
			parts := strings.SplitN(line, " ", 10)
			if len(parts) == 10 {
				xy := parts[1]
				p := parts[9]
				if tab := strings.IndexByte(p, '\t'); tab >= 0 {
					p = p[:tab]
				}
				p = filepath.ToSlash(p)
				if len(xy) >= 2 {
					if xy[0] != '.' {
						snap.Staged = append(snap.Staged, git.FileStatus{RelPath: p, Code: "R", Staged: true})
					}
					if xy[1] != '.' {
						snap.Unstaged = append(snap.Unstaged, git.FileStatus{RelPath: p, Code: string(xy[1]), Unstaged: true})
					}
				}
			}
		case strings.HasPrefix(line, "? "):
			p := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(line, "? ")), "/")
			snap.Unstaged = append(snap.Unstaged, git.FileStatus{RelPath: p, Code: "U", Unstaged: true})
		case strings.HasPrefix(line, "! "):
			p := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(line, "! ")), "/")
			if p != "" {
				snap.Ignored[p] = true
			}
		}
	}
	return snap
}

func gitHeadRelationInDir(ctx context.Context, dir, targetRef string) (aheadOfTarget, behindTarget int, ok bool) {
	raw := nonEmptyFSPath(dir)
	targetRef = strings.TrimSpace(targetRef)
	if raw == "" || targetRef == "" {
		return 0, 0, false
	}
	out, err := runGitCaptureInDir(ctx, raw, "rev-list", "--left-right", "--count", "HEAD..."+targetRef)
	if err != nil {
		return 0, 0, false
	}
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return 0, 0, false
	}
	ahead, err1 := strconv.Atoi(fields[0])
	behind, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return ahead, behind, true
}

func gitShowIndexFileInDir(ctx context.Context, dir, relPath string) (string, error) {
	raw := nonEmptyFSPath(dir)
	rel := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(nonEmptyFSPath(relPath)), "./"))
	if raw == "" || rel == "" || rel == "." {
		return "", fmt.Errorf("file path is required")
	}
	return runGitCaptureInDir(ctx, raw, "show", ":"+rel)
}

// nonEmptyWorktreePath preserves raw filesystem paths (including legitimate
// leading/trailing spaces such as ".../repo ") while treating empty or
// non-existent whitespace-only strings as empty.
func nonEmptyWorktreePath(p string) string {
	if p == "" {
		return ""
	}
	if strings.TrimSpace(p) == "" {
		if _, err := os.Lstat(p); err != nil {
			return ""
		}
	}
	return p
}

func worktreePathContainsDotDot(p string) bool {
	for start := 0; start < len(p); {
		for start < len(p) && (os.IsPathSeparator(p[start]) || p[start] == '/') {
			start++
		}
		end := start
		for end < len(p) && !os.IsPathSeparator(p[end]) && p[end] != '/' {
			end++
		}
		if end > start && p[start:end] == ".." {
			return true
		}
		start = end
	}
	return false
}

func joinRawWorktreePath(dir, name string) string {
	if dir == "" {
		return name
	}
	if os.IsPathSeparator(dir[len(dir)-1]) {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}

func splitRawWorktreePathLast(p string) (parent, base string, ok bool) {
	volLen := len(filepath.VolumeName(p))
	rootEnd := volLen
	for rootEnd < len(p) && os.IsPathSeparator(p[rootEnd]) {
		rootEnd++
	}
	end := len(p)
	for end > rootEnd && os.IsPathSeparator(p[end-1]) {
		end--
	}
	if end <= rootEnd {
		return "", "", false
	}
	sep := end - 1
	for sep >= rootEnd && !os.IsPathSeparator(p[sep]) {
		sep--
	}
	base = p[sep+1 : end]
	if sep < rootEnd {
		parent = p[:rootEnd]
	} else {
		pEnd := sep
		for pEnd > rootEnd && os.IsPathSeparator(p[pEnd-1]) {
			pEnd--
		}
		parent = p[:pEnd]
	}
	if parent == "" {
		return "", "", false
	}
	return parent, base, true
}

// safeCleanWorktreePath normalizes a non-empty worktree path without stripping
// significant leading/trailing spaces or lexically collapsing "<symlink>/..".
func safeCleanWorktreePath(p string) string {
	raw := nonEmptyWorktreePath(p)
	if raw == "" {
		return ""
	}
	if !worktreePathContainsDotDot(raw) {
		return filepath.Clean(raw)
	}
	if eval, err := filepath.EvalSymlinks(raw); err == nil && nonEmptyWorktreePath(eval) != "" {
		return filepath.Clean(eval)
	}
	return raw
}

func evalCanonicalWorktreePath(raw string) string {
	if raw == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(raw); err == nil && nonEmptyWorktreePath(resolved) != "" {
		return filepath.Clean(resolved)
	}
	cur := raw
	var tail []string
	for {
		parent, base, ok := splitRawWorktreePathLast(cur)
		if !ok || base == ".." {
			return safeCleanWorktreePath(raw)
		}
		tail = append(tail, base)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && nonEmptyWorktreePath(resolved) != "" {
			out := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				out = joinRawWorktreePath(out, tail[i])
			}
			return out
		}
	}
}

// sameWorktreeDir compares two worktree or repo paths by resolving actual
// filesystem objects first, preserving raw trailing/leading spaces and never
// lexically collapsing "<symlink>/.." into the wrong parent directory.
func sameWorktreeDir(a, b string) bool {
	ra, rb := nonEmptyWorktreePath(a), nonEmptyWorktreePath(b)
	if ra == "" || rb == "" {
		return false
	}
	if ra == rb {
		return true
	}
	ia, errA := os.Stat(ra)
	ib, errB := os.Stat(rb)
	if errA == nil && errB == nil {
		if ia.IsDir() != ib.IsDir() {
			return false
		}
		return os.SameFile(ia, ib)
	}
	if (errA == nil && errors.Is(errB, os.ErrNotExist)) ||
		(errB == nil && errors.Is(errA, os.ErrNotExist)) {
		return false
	}
	ca := evalCanonicalWorktreePath(ra)
	cb := evalCanonicalWorktreePath(rb)
	if ca == "" || cb == "" {
		return false
	}
	if ca == cb {
		return true
	}
	if worktreePathContainsDotDot(ca) || worktreePathContainsDotDot(cb) {
		return false
	}
	return filepath.Clean(ca) == filepath.Clean(cb)
}

type worktreeRebindPin struct {
	TargetID           string
	RunID              string
	SessionID          string
	Version            int64
	HasVersionPin      bool
	Workdir            string
	RepoRoot           string
	ExpectedGitDir     string
	ExpectedInstanceID string
	ExpectedBranch     string
	HasBranchPin       bool
	RequireInstancePin bool
}

// rebindLegacyWorktreeTarget executes explicit user-confirmed worktree rebind
// transactionally across SessionStore, Session memory, and Hub TargetSpec.
func (a *App) rebindLegacyWorktreeTarget(targetID, sessionID string) error {
	return a.rebindLegacyWorktreeTargetWithPin(worktreeRebindPin{
		TargetID:  strings.TrimSpace(targetID),
		SessionID: strings.TrimSpace(sessionID),
	})
}

// rebindLegacyWorktreeTargetWithPin pins TargetID, RunID, SessionID, Version,
// Workdir, RepoRoot, and the confirmed worktree identity (GitDir, InstanceID,
// Branch / detached HEAD) so partial storage failures roll back cleanly, blank
// unconfirmed previews never bypass confirmation, and concurrent target
// switches or concurrent session saves never get clobbered.
func (a *App) rebindLegacyWorktreeTargetWithPin(pin worktreeRebindPin) error {
	if a == nil || a.winClosed.Load() {
		return errors.New("app unavailable")
	}
	mgr := a.ai.mgrAtomic.Load()
	if mgr == nil || mgr.IsClosed() {
		return errors.New("AI 管理器不可用")
	}
	tid := strings.TrimSpace(pin.TargetID)
	sid := strings.TrimSpace(pin.SessionID)
	hub := a.appHub()
	if hub != nil && tid == "" && sid != "" {
		if snap, ok := mgr.SessionSnapshot(sid); ok && strings.TrimSpace(snap.TargetID) != "" {
			tid = strings.TrimSpace(snap.TargetID)
		}
		if tid == "" {
			for _, t := range hub.Targets() {
				if t != nil && t.Location == ai.LocationWorktree && strings.TrimSpace(t.SessionID) == sid {
					tid = t.TargetID
					break
				}
			}
		}
	}

	var (
		pinnedRunID         = strings.TrimSpace(pin.RunID)
		pinnedVersion       = pin.Version
		pinnedSpecSessionID string
		pinnedWorkdir       = nonEmptyWorktreePath(pin.Workdir)
		pinnedRepoRoot      = nonEmptyWorktreePath(pin.RepoRoot)
		hasHubTarget        bool
	)
	if tid != "" {
		if hub == nil {
			return errors.New("任务状态中心不可用，无法重绑工作树")
		}
		spec := hub.Target(tid)
		if spec == nil {
			return errors.New("未找到对应工作树目标，无法重绑")
		}
		if spec.Location != ai.LocationWorktree {
			return errors.New("目标不是工作树任务，无法重绑")
		}
		if spec.CleanupState != "" && spec.CleanupState != ai.CleanupNone {
			return errors.New("工作树目标正在清理或已清理，无法重绑")
		}
		if spec.LandState != "" && spec.LandState != ai.LandNone {
			return errors.New("工作树目标已合入或已归档，无法重绑")
		}
		if ai.EffectiveDeleteAccess(hub, spec, a.windowID()) != ai.AccessManage {
			return errors.New("当前窗口没有该工作树的管理权限，无法重绑")
		}
		if pinnedRunID != "" && spec.RunID != pinnedRunID {
			return errors.New("目标已切换至新运行，请重新确认重绑")
		}
		if pin.HasVersionPin && spec.Version != pinnedVersion {
			return errors.New("目标状态已变更，请重新确认重绑")
		}
		if sid != "" && strings.TrimSpace(spec.SessionID) != "" && strings.TrimSpace(spec.SessionID) != sid {
			return errors.New("目标绑定的会话已变更，请重新确认重绑")
		}
		if sid != "" {
			if snap, ok := mgr.SessionSnapshot(sid); ok && strings.TrimSpace(snap.TargetID) != "" && strings.TrimSpace(snap.TargetID) != tid {
				return errors.New("会话已绑定到其他工作树目标，无法重绑")
			}
		}
		specWorkdir := nonEmptyWorktreePath(spec.Workdir)
		specRepoRoot := nonEmptyWorktreePath(spec.RepoCanonicalID)
		if pinnedWorkdir != "" && specWorkdir != "" && !sameWorktreeDir(pinnedWorkdir, specWorkdir) {
			return errors.New("目标工作树目录已变更，请重新确认重绑")
		}
		if pinnedRepoRoot != "" && specRepoRoot != "" && !sameWorktreeDir(pinnedRepoRoot, specRepoRoot) {
			return errors.New("目标仓库根目录已变更，请重新确认重绑")
		}
		pinnedRunID = spec.RunID
		pinnedVersion = spec.Version
		pinnedSpecSessionID = strings.TrimSpace(spec.SessionID)
		if pinnedSpecSessionID != "" && sid == "" {
			sid = pinnedSpecSessionID
		}
		if specWorkdir != "" {
			pinnedWorkdir = specWorkdir
		}
		if specRepoRoot != "" {
			pinnedRepoRoot = specRepoRoot
		}
		hasHubTarget = true
	}

	var (
		pinnedSessTargetID  string
		hasPinnedSessTarget bool
	)
	if sid != "" {
		if snap, ok := mgr.SessionSnapshot(sid); ok {
			if hasHubTarget && strings.TrimSpace(snap.TargetID) != "" && strings.TrimSpace(snap.TargetID) != tid {
				return errors.New("会话已绑定到其他工作树目标，无法重绑")
			}
			pinnedSessTargetID = strings.TrimSpace(snap.TargetID)
			hasPinnedSessTarget = true
		}
	}

	// Refuse unconfirmed blank-instance previews when a confirmation pin was
	// captured from UI (HasVersionPin || RequireInstancePin): stamp disk preview
	// only and require the user to confirm the newly visible identity!
	if (pin.RequireInstancePin || pin.HasVersionPin) && strings.TrimSpace(pin.ExpectedInstanceID) == "" {
		refreshDir := pinnedWorkdir
		refreshRepo := pinnedRepoRoot
		if refreshDir == "" && sid != "" {
			if snap, ok := mgr.SessionSnapshot(sid); ok {
				refreshDir = nonEmptyWorktreePath(snap.BoundWorkdir)
				if refreshDir == "" {
					refreshDir = nonEmptyWorktreePath(snap.WorkspaceRoot)
				}
				if refreshRepo == "" {
					refreshRepo = nonEmptyWorktreePath(snap.BoundRepoRoot)
				}
			}
		}
		if refreshDir != "" {
			if _, _, _, stampErr := ai.StampWorktreeInstanceID(refreshDir, refreshRepo); stampErr != nil {
				return stampErr
			}
		}
		return errors.New("当前工作树尚未生成可确认的实例标识，已刷新标识，请核对后再次确认重绑")
	}
	if pin.RequireInstancePin {
		if nonEmptyWorktreePath(pin.ExpectedGitDir) == "" || (!pin.HasBranchPin && strings.TrimSpace(pin.ExpectedBranch) == "") {
			return errors.New("工作树确认信息不完整（缺少管理目录或分支状态），请刷新预览后重新确认重绑")
		}
	}

	txID := fmt.Sprintf("rebind-%d-%d", time.Now().UnixNano(), rebindTxSeq.Add(1))

	var (
		committedHubBefore *ai.TargetSpec
		stagedAfter        *ai.TargetSpec
		stagedHub          bool
		finalizedHub       bool
	)

	verifyPreviewOnDisk := func(p ai.WorktreeRebindPreview) error {
		verifyDir := nonEmptyWorktreePath(p.Workdir)
		if verifyDir == "" {
			verifyDir = pinnedWorkdir
		}
		verifyRepo := nonEmptyWorktreePath(p.RepoRoot)
		if verifyRepo == "" {
			verifyRepo = pinnedRepoRoot
		}
		expectedBranch := strings.TrimSpace(p.WorktreeBranch)
		expectDetached := p.WorktreeDetached
		if pin.HasBranchPin || strings.TrimSpace(pin.ExpectedBranch) != "" {
			if strings.TrimSpace(p.WorktreeBranch) != strings.TrimSpace(pin.ExpectedBranch) {
				return errors.New("工作树分支在确认期间已变更，请重新确认")
			}
			expectedBranch = strings.TrimSpace(pin.ExpectedBranch)
			expectDetached = expectedBranch == ""
			if p.WorktreeDetached != expectDetached {
				return errors.New("工作树分支在确认期间已变更，请重新确认")
			}
		}
		if expGD := nonEmptyWorktreePath(pin.ExpectedGitDir); expGD != "" && (nonEmptyWorktreePath(p.WorktreeGitDir) == "" || !sameWorktreeDir(p.WorktreeGitDir, expGD)) {
			return errors.New("工作树管理目录在确认期间已变更，请重新确认")
		}
		if _, _, actualBranch, err := ai.VerifyWorktreeInstanceFull(verifyDir, verifyRepo, p.WorktreeGitDir, p.WorktreeInstanceID, expectedBranch, expectDetached); err != nil {
			return fmt.Errorf("工作树实例在提交期间已变更：%w", err)
		} else if (pin.HasBranchPin || strings.TrimSpace(pin.ExpectedBranch) != "") && strings.TrimSpace(actualBranch) != strings.TrimSpace(pin.ExpectedBranch) {
			return errors.New("工作树分支在提交期间已变更，请重新确认")
		}
		return nil
	}

	verifyPostFinalizeHubState := func(p ai.WorktreeRebindPreview) error {
		after := hub.Target(tid)
		if after == nil ||
			after.RunID != pinnedRunID ||
			after.PendingRebindTxID != "" ||
			after.Location != ai.LocationWorktree ||
			(after.CleanupState != "" && after.CleanupState != ai.CleanupNone) ||
			(after.LandState != "" && after.LandState != ai.LandNone) ||
			strings.TrimSpace(after.SessionID) != pinnedSpecSessionID ||
			after.WorktreeInstanceID != p.WorktreeInstanceID ||
			nonEmptyWorktreePath(after.WorktreeGitDir) == "" ||
			!sameWorktreeDir(after.WorktreeGitDir, p.WorktreeGitDir) ||
			strings.TrimSpace(after.Branch) != strings.TrimSpace(p.WorktreeBranch) ||
			after.WorktreeDetached != p.WorktreeDetached {
			return errors.New("工作树目标在重绑最终提交期间已发生变更，请重新确认")
		}
		if stagedAfter != nil && after.Availability != stagedAfter.Availability {
			return errors.New("目标工作树可用性在重绑最终提交期间已变更，请重新确认")
		}
		if stagedAfter != nil && nonEmptyWorktreePath(stagedAfter.Workdir) != "" {
			afterDir := nonEmptyWorktreePath(after.Workdir)
			if afterDir == "" || !sameWorktreeDir(afterDir, stagedAfter.Workdir) {
				return errors.New("目标工作树目录在重绑最终提交期间已变更，请重新确认")
			}
		} else if afterDir := nonEmptyWorktreePath(after.Workdir); pinnedWorkdir != "" && afterDir != "" && !sameWorktreeDir(afterDir, pinnedWorkdir) {
			return errors.New("目标工作树目录在重绑最终提交期间已变更，请重新确认")
		}
		if stagedAfter != nil && nonEmptyWorktreePath(stagedAfter.RepoCanonicalID) != "" {
			afterRepo := nonEmptyWorktreePath(after.RepoCanonicalID)
			if afterRepo == "" || !sameWorktreeDir(afterRepo, stagedAfter.RepoCanonicalID) {
				return errors.New("目标仓库根目录在重绑最终提交期间已变更，请重新确认")
			}
		} else if afterRepo := nonEmptyWorktreePath(after.RepoCanonicalID); pinnedRepoRoot != "" && afterRepo != "" && !sameWorktreeDir(afterRepo, pinnedRepoRoot) {
			return errors.New("目标仓库根目录在重绑最终提交期间已变更，请重新确认")
		}
		return nil
	}

	applyHubTargetBinding := func(p ai.WorktreeRebindPreview, pendingTxID string) error {
		if !hasHubTarget {
			return nil
		}
		if a.winClosed.Load() {
			return errors.New("窗口已关闭，重绑已中止")
		}
		cur := hub.Target(tid)
		if cur == nil {
			return errors.New("工作树目标已移除，重绑已中止")
		}
		if cur.Location != ai.LocationWorktree {
			return errors.New("目标类型已变更，重绑已中止")
		}
		if cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone {
			return errors.New("工作树目标正在清理或已清理，重绑已中止")
		}
		if cur.LandState != "" && cur.LandState != ai.LandNone {
			return errors.New("工作树目标已合入或已归档，重绑已中止")
		}
		if cur.RunID != pinnedRunID {
			return errors.New("目标已切换至新运行，旧重绑请求已中止")
		}
		if strings.TrimSpace(cur.SessionID) != pinnedSpecSessionID {
			return errors.New("目标绑定的会话已变更，旧重绑请求已中止")
		}
		if cur.Version != pinnedVersion {
			return fmt.Errorf("%w: 目标在重绑期间发生变化，请重新确认", ai.ErrVersionConflict)
		}
		if curDir := nonEmptyWorktreePath(cur.Workdir); pinnedWorkdir != "" && curDir != "" && !sameWorktreeDir(curDir, pinnedWorkdir) {
			return errors.New("目标工作树目录已变更，旧重绑请求已中止")
		}
		if pDir := nonEmptyWorktreePath(p.Workdir); pinnedWorkdir != "" && pDir != "" && !sameWorktreeDir(pDir, pinnedWorkdir) {
			return errors.New("会话目录与目标工作树目录不一致，旧重绑请求已中止")
		}
		if curRepo := nonEmptyWorktreePath(cur.RepoCanonicalID); pinnedRepoRoot != "" && curRepo != "" && !sameWorktreeDir(curRepo, pinnedRepoRoot) {
			return errors.New("目标仓库根目录已变更，旧重绑请求已中止")
		}
		if ai.EffectiveDeleteAccess(hub, cur, a.windowID()) != ai.AccessManage {
			return errors.New("当前窗口已失去该工作树的管理权限，重绑已中止")
		}
		if err := verifyPreviewOnDisk(p); err != nil {
			return err
		}
		before := cur.Clone()
		updated := cur.Clone()
		updated.WorktreeGitDir = p.WorktreeGitDir
		updated.WorktreeInstanceID = p.WorktreeInstanceID
		updated.Branch = strings.TrimSpace(p.WorktreeBranch)
		updated.WorktreeDetached = p.WorktreeDetached
		if pDir := nonEmptyWorktreePath(p.Workdir); pDir != "" {
			updated.Workdir = safeCleanWorktreePath(pDir)
		}
		if pRepo := nonEmptyWorktreePath(p.RepoRoot); pRepo != "" {
			updated.RepoCanonicalID = safeCleanWorktreePath(pRepo)
		}
		updated.Availability = ai.AvailAvailable
		updated.InvalidateVerification()
		updated.PendingRebindTxID = pendingTxID
		updated.Version = pinnedVersion + 1
		updated.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(updated, pinnedRunID, pinnedVersion); err != nil {
			return err
		}
		committedHubBefore = before
		stagedAfter = updated.Clone()
		stagedHub = pendingTxID != ""
		if pendingTxID == "" {
			finalizedHub = true
			if err := verifyPostFinalizeHubState(p); err != nil {
				return err
			}
			if err := verifyPreviewOnDisk(p); err != nil {
				return err
			}
		}
		return nil
	}

	stageHubTarget := func(p ai.WorktreeRebindPreview) error {
		return applyHubTargetBinding(p, txID)
	}

	finalizeHubTarget := func(p ai.WorktreeRebindPreview) error {
		if !hasHubTarget {
			return nil
		}
		for attempt := 0; attempt < 3; attempt++ {
			if a.winClosed.Load() {
				return errors.New("窗口已关闭，重绑提交已中止")
			}
			cur := hub.Target(tid)
			if cur == nil {
				return errors.New("工作树目标已移除，重绑提交已中止")
			}
			if cur.Location != ai.LocationWorktree {
				return errors.New("目标类型已变更，重绑提交已中止")
			}
			if cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone {
				return errors.New("工作树目标正在清理或已清理，重绑提交已中止")
			}
			if cur.LandState != "" && cur.LandState != ai.LandNone {
				return errors.New("工作树目标已合入或已归档，重绑提交已中止")
			}
			if cur.RunID != pinnedRunID {
				return errors.New("目标已切换至新运行，旧重绑已中止")
			}
			if cur.PendingRebindTxID != txID {
				return errors.New("工作树重绑事务已被替代，已中止")
			}
			if strings.TrimSpace(cur.SessionID) != pinnedSpecSessionID {
				return errors.New("目标绑定的会话已变更，已中止")
			}
			if ai.EffectiveDeleteAccess(hub, cur, a.windowID()) != ai.AccessManage {
				return errors.New("当前窗口已失去管理权限，已中止")
			}
			if cur.WorktreeInstanceID != p.WorktreeInstanceID ||
				nonEmptyWorktreePath(cur.WorktreeGitDir) == "" ||
				!sameWorktreeDir(cur.WorktreeGitDir, p.WorktreeGitDir) ||
				strings.TrimSpace(cur.Branch) != strings.TrimSpace(p.WorktreeBranch) ||
				cur.WorktreeDetached != p.WorktreeDetached {
				return errors.New("工作树目标绑定在提交期间已变更，已中止")
			}
			if stagedAfter != nil && cur.Availability != stagedAfter.Availability {
				return errors.New("目标工作树可用性已变更，已中止")
			}
			if stagedAfter != nil && nonEmptyWorktreePath(stagedAfter.Workdir) != "" {
				curDir := nonEmptyWorktreePath(cur.Workdir)
				if curDir == "" || !sameWorktreeDir(curDir, stagedAfter.Workdir) {
					return errors.New("目标工作树目录已变更，已中止")
				}
			} else if curDir := nonEmptyWorktreePath(cur.Workdir); pinnedWorkdir != "" && curDir != "" && !sameWorktreeDir(curDir, pinnedWorkdir) {
				return errors.New("目标工作树目录已变更，已中止")
			}
			if stagedAfter != nil && nonEmptyWorktreePath(stagedAfter.RepoCanonicalID) != "" {
				curRepo := nonEmptyWorktreePath(cur.RepoCanonicalID)
				if curRepo == "" || !sameWorktreeDir(curRepo, stagedAfter.RepoCanonicalID) {
					return errors.New("目标仓库根目录已变更，已中止")
				}
			} else if curRepo := nonEmptyWorktreePath(cur.RepoCanonicalID); pinnedRepoRoot != "" && curRepo != "" && !sameWorktreeDir(curRepo, pinnedRepoRoot) {
				return errors.New("目标仓库根目录已变更，已中止")
			}
			if sid != "" {
				snap, ok := mgr.SessionSnapshot(sid)
				if !ok ||
					(hasPinnedSessTarget && strings.TrimSpace(snap.TargetID) != pinnedSessTargetID) ||
					(!hasPinnedSessTarget && strings.TrimSpace(snap.TargetID) != "" && strings.TrimSpace(snap.TargetID) != tid) {
					return errors.New("会话绑定目标已变更，重绑提交已中止")
				}
			}
			// Re-verify the physical worktree on disk immediately before clearing
			// PendingRebindTxID so branch switches or recreated worktrees never
			// publish a finalized writable target.
			if err := verifyPreviewOnDisk(p); err != nil {
				return err
			}
			finalized := cur.Clone()
			finalized.PendingRebindTxID = ""
			finalized.Version = cur.Version + 1
			finalized.UpdatedAt = time.Now()
			err := hub.UpsertTargetCASRun(finalized, pinnedRunID, cur.Version)
			if err == nil {
				finalizedHub = true
				if err := verifyPostFinalizeHubState(p); err != nil {
					return err
				}
				if err := verifyPreviewOnDisk(p); err != nil {
					return err
				}
				if sid != "" {
					snap, ok := mgr.SessionSnapshot(sid)
					if !ok ||
						(hasPinnedSessTarget && strings.TrimSpace(snap.TargetID) != pinnedSessTargetID) ||
						(!hasPinnedSessTarget && strings.TrimSpace(snap.TargetID) != "" && strings.TrimSpace(snap.TargetID) != tid) {
						return errors.New("会话绑定目标在重绑最终提交期间已发生变更，已回滚重绑")
					}
				}
				return nil
			}
			if errors.Is(err, ai.ErrVersionConflict) {
				continue
			}
			return err
		}
		return ai.ErrVersionConflict
	}

	compensateHubTarget := func() error {
		if (!stagedHub && !finalizedHub) || committedHubBefore == nil || stagedAfter == nil || !hasHubTarget || hub == nil {
			return nil
		}
		sameStagedPath := func(curPath, stagedPath string) bool {
			c := nonEmptyWorktreePath(curPath)
			s := nonEmptyWorktreePath(stagedPath)
			if c == "" && s == "" {
				return true
			}
			if c == "" || s == "" {
				return false
			}
			return sameWorktreeDir(c, s)
		}
		for attempt := 0; attempt < 5; attempt++ {
			cur := hub.Target(tid)
			if cur == nil || cur.RunID != pinnedRunID {
				return nil
			}
			if !finalizedHub {
				if cur.PendingRebindTxID != txID {
					return nil
				}
			} else {
				if cur.PendingRebindTxID != "" || cur.Location != ai.LocationWorktree {
					return nil
				}
				// If a concurrent rebind/writer already installed a different
				// non-empty WorktreeInstanceID, a newer binding owns this target;
				// never overwrite any of its fields.
				if cur.WorktreeInstanceID != "" && cur.WorktreeInstanceID != stagedAfter.WorktreeInstanceID {
					return nil
				}
			}

			beforeCopy := committedHubBefore.Clone()
			restored := cur.Clone()
			revertedAny := false

			// Revert each staged field independently ONLY if cur STILL holds
			// the exact value written by our Phase 1 commit (stagedAfter).
			instMatchesStaged := cur.WorktreeInstanceID == stagedAfter.WorktreeInstanceID
			if beforeCopy.WorktreeInstanceID != stagedAfter.WorktreeInstanceID && instMatchesStaged {
				restored.WorktreeInstanceID = beforeCopy.WorktreeInstanceID
				revertedAny = true
			}

			gitDirMatchesStaged := sameStagedPath(cur.WorktreeGitDir, stagedAfter.WorktreeGitDir)
			if beforeCopy.WorktreeGitDir != stagedAfter.WorktreeGitDir && gitDirMatchesStaged {
				restored.WorktreeGitDir = beforeCopy.WorktreeGitDir
				revertedAny = true
			}

			branchUnitMatchesStaged := strings.TrimSpace(cur.Branch) == strings.TrimSpace(stagedAfter.Branch) &&
				cur.WorktreeDetached == stagedAfter.WorktreeDetached
			if (beforeCopy.Branch != stagedAfter.Branch || beforeCopy.WorktreeDetached != stagedAfter.WorktreeDetached) && branchUnitMatchesStaged {
				restored.Branch = beforeCopy.Branch
				restored.WorktreeDetached = beforeCopy.WorktreeDetached
				revertedAny = true
			}

			// In finalizedHub mode, require that either at least one of our 4
			// core worktree identity fields reverted, or all 4 core identity
			// fields still match what we staged (e.g. only Workdir/Availability
			// had changed in Phase 1).
			if finalizedHub && !revertedAny {
				if !(instMatchesStaged && gitDirMatchesStaged && branchUnitMatchesStaged) {
					return nil
				}
			}

			// Workdir: revert ONLY if Phase 1 changed it and cur.Workdir still
			// points to stagedAfter.Workdir; preserve concurrent newer-workdir.
			if beforeCopy.Workdir != stagedAfter.Workdir && sameStagedPath(cur.Workdir, stagedAfter.Workdir) {
				restored.Workdir = beforeCopy.Workdir
				revertedAny = true
			}

			// RepoCanonicalID: revert ONLY if Phase 1 changed it and
			// cur.RepoCanonicalID still points to stagedAfter.RepoCanonicalID.
			if beforeCopy.RepoCanonicalID != stagedAfter.RepoCanonicalID && sameStagedPath(cur.RepoCanonicalID, stagedAfter.RepoCanonicalID) {
				restored.RepoCanonicalID = beforeCopy.RepoCanonicalID
				revertedAny = true
			}

			// Availability: revert ONLY if CleanupState is none, Phase 1
			// changed Availability, and cur.Availability still equals
			// stagedAfter.Availability; preserve concurrent AvailMissing.
			if (cur.CleanupState == "" || cur.CleanupState == ai.CleanupNone) &&
				beforeCopy.Availability != stagedAfter.Availability &&
				cur.Availability == stagedAfter.Availability {
				restored.Availability = beforeCopy.Availability
				revertedAny = true
			}

			// PendingRebindTxID: clear ONLY our own txID, never touching a
			// different concurrent PendingRebindTxID.
			if cur.PendingRebindTxID == txID {
				restored.PendingRebindTxID = beforeCopy.PendingRebindTxID
				revertedAny = true
			}

			if !revertedAny {
				return nil
			}

			if cur.VerifyState == stagedAfter.VerifyState {
				restored.VerifyState = beforeCopy.VerifyState
			}
			restored.InvalidateVerification()
			restored.Version = cur.Version + 1
			restored.UpdatedAt = time.Now()
			err := hub.UpsertTargetCASRun(restored, pinnedRunID, cur.Version)
			if err == nil {
				return nil
			}
			if errors.Is(err, ai.ErrVersionConflict) {
				continue
			}
			return err
		}
		return ai.ErrVersionConflict
	}

	if sid != "" {
		expInst := strings.TrimSpace(pin.ExpectedInstanceID)
		expGD := nonEmptyWorktreePath(pin.ExpectedGitDir)
		expBranch := strings.TrimSpace(pin.ExpectedBranch)
		hasBranch := pin.HasBranchPin || expBranch != ""
		var expectation ai.WorktreeRebindExpectation
		if expInst != "" {
			if pinnedWorkdir != "" {
				if snap, ok := mgr.SessionSnapshot(sid); ok {
					sessDir := nonEmptyWorktreePath(snap.BoundWorkdir)
					if sessDir == "" {
						sessDir = nonEmptyWorktreePath(snap.WorkspaceRoot)
					}
					if sessDir != "" && !sameWorktreeDir(sessDir, pinnedWorkdir) {
						return errors.New("会话目录与目标工作树目录不一致，无法重绑")
					}
				}
			}
			expectation = ai.WorktreeRebindExpectation{
				InstanceID: expInst,
				GitDir:     expGD,
				Branch:     expBranch,
				HasBranch:  hasBranch,
			}
		} else {
			preview, err := mgr.PrepareWorktreeRebind(sid)
			if err != nil {
				return err
			}
			if pDir := nonEmptyWorktreePath(preview.Workdir); pinnedWorkdir != "" && pDir != "" && !sameWorktreeDir(pDir, pinnedWorkdir) {
				return errors.New("会话目录与目标工作树目录不一致，无法重绑")
			}
			if expGD != "" && (nonEmptyWorktreePath(preview.WorktreeGitDir) == "" || !sameWorktreeDir(preview.WorktreeGitDir, expGD)) {
				return errors.New("工作树管理目录在确认期间已变更，请重新确认")
			}
			if hasBranch && strings.TrimSpace(preview.WorktreeBranch) != expBranch {
				return errors.New("工作树分支在确认期间已变更，请重新确认")
			}
			expectation = ai.WorktreeRebindExpectation{
				InstanceID: preview.WorktreeInstanceID,
				GitDir:     preview.WorktreeGitDir,
				Branch:     preview.WorktreeBranch,
				HasBranch:  true,
			}
			if expGD != "" {
				expectation.GitDir = expGD
			}
			if hasBranch {
				expectation.Branch = expBranch
				expectation.HasBranch = true
			}
		}
		return mgr.RebindWorktreeInstanceTx2(
			sid,
			expectation,
			stageHubTarget,
			finalizeHubTarget,
			compensateHubTarget,
		)
	}

	if !hasHubTarget || pinnedWorkdir == "" {
		return errors.New("未找到对应工作树会话")
	}
	var gitDir, instID, branch string
	var err error
	expGD := nonEmptyWorktreePath(pin.ExpectedGitDir)
	if exp := strings.TrimSpace(pin.ExpectedInstanceID); exp != "" {
		expBranch := strings.TrimSpace(pin.ExpectedBranch)
		expectDetached := pin.HasBranchPin && expBranch == ""
		gitDir, instID, branch, err = ai.VerifyWorktreeInstanceFull(pinnedWorkdir, pinnedRepoRoot, expGD, exp, expBranch, expectDetached)
		if err != nil {
			return fmt.Errorf("工作树实例在确认期间已变更：%w", err)
		}
	} else {
		gitDir, instID, branch, err = ai.StampWorktreeInstanceID(pinnedWorkdir, pinnedRepoRoot)
		if err != nil {
			return err
		}
	}
	if exp := strings.TrimSpace(pin.ExpectedInstanceID); exp != "" && instID != exp {
		return errors.New("工作树实例在确认期间已变更，请重新确认")
	}
	if expGD != "" && (nonEmptyWorktreePath(gitDir) == "" || !sameWorktreeDir(gitDir, expGD)) {
		return errors.New("工作树管理目录在确认期间已变更，请重新确认")
	}
	if (pin.HasBranchPin || strings.TrimSpace(pin.ExpectedBranch) != "") &&
		strings.TrimSpace(branch) != strings.TrimSpace(pin.ExpectedBranch) {
		return errors.New("工作树分支在确认期间已变更，请重新确认")
	}
	branch = strings.TrimSpace(branch)
	if err := applyHubTargetBinding(ai.WorktreeRebindPreview{
		Workdir:            pinnedWorkdir,
		RepoRoot:           pinnedRepoRoot,
		WorktreeGitDir:     gitDir,
		WorktreeInstanceID: instID,
		WorktreeBranch:     branch,
		WorktreeDetached:   branch == "",
	}, ""); err != nil {
		if finalizedHub {
			if compErr := compensateHubTarget(); compErr != nil {
				return errors.Join(err, compErr)
			}
		}
		return err
	}
	return nil
}

func markLiveSlotWindowDraining(targetID, runID string) (alreadyDraining bool) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return false
	}
	k := liveSlotMgrKey{targetID: targetID, runID: strings.TrimSpace(runID)}
	liveSlotMgrMu.Lock()
	alreadyDraining = liveSlotWindowDraining[k]
	liveSlotWindowDraining[k] = true
	liveSlotMgrMu.Unlock()
	return alreadyDraining
}

func isLiveSlotWindowDraining(targetID, runID string) bool {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return false
	}
	r := strings.TrimSpace(runID)
	liveSlotMgrMu.RLock()
	draining := liveSlotWindowDraining[liveSlotMgrKey{targetID: targetID, runID: r}]
	if !draining && r != "" {
		draining = liveSlotWindowDraining[liveSlotMgrKey{targetID: targetID, runID: ""}]
	}
	liveSlotMgrMu.RUnlock()
	return draining
}

func markLiveHolderStoppingCAS(hub *ai.Hub, targetID, expectedRunID string) {
	if hub == nil || strings.TrimSpace(targetID) == "" {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		spec := hub.Target(targetID)
		if spec == nil {
			break
		}
		if expectedRunID != "" && spec.RunID != expectedRunID {
			break
		}
		if spec.ExecState == ai.ExecInterrupted {
			break
		}
		if h := lookupLiveRunHandle(targetID, spec.RunID); h != nil && h.isPhysicalDrifted() {
			break
		}
		if spec.ExecState != ai.ExecStarting && spec.ExecState != ai.ExecRunning {
			break
		}
		prevVer := spec.Version
		spec.ExecState = ai.ExecStopping
		spec.Version = prevVer + 1
		spec.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(spec, spec.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
			break
		}
	}
}

func markLiveHolderInterruptedCAS(hub *ai.Hub, targetID, expectedRunID string) {
	if hub == nil || strings.TrimSpace(targetID) == "" {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		spec := hub.Target(targetID)
		if spec == nil {
			break
		}
		if expectedRunID != "" && spec.RunID != expectedRunID {
			break
		}
		switch spec.ExecState {
		case ai.ExecQueued, ai.ExecStarting, ai.ExecRunning, ai.ExecStopping:
			// Eligible non-terminal active/woken state.
		default:
			return
		}
		prevVer := spec.Version
		spec.ExecState = ai.ExecInterrupted
		spec.Version = prevVer + 1
		spec.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(spec, spec.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
			break
		}
	}
}

// releaseWindowLiveSchedulerWithMgr cancels only queued Live FIFO entries owned
// by winID and transfers any still-running active Live write holders to a
// process-level drain goroutine that waits for Manager.SessionExitChan before
// marking ExecInterrupted and handing the slot off to the next FIFO waiter.
func releaseWindowLiveSchedulerWithMgr(hub *ai.Hub, winID string, ownerMgr *ai.Manager) {
	winID = strings.TrimSpace(winID)
	if hub == nil || winID == "" {
		return
	}
	removedQueued, activeHolders := hub.Scheduler().CancelWindowQueuedOnly(winID)
	now := time.Now()
	for _, entry := range removedQueued {
		if entry.TargetID == "" {
			continue
		}
		deleteQueuedLivePhysicalDir(entry.TargetID, entry.RunID)
		for attempt := 0; attempt < 3; attempt++ {
			spec := hub.Target(entry.TargetID)
			if spec == nil {
				break
			}
			if entry.RunID != "" && spec.RunID != entry.RunID {
				break
			}
			if spec.ExecState != ai.ExecQueued {
				break
			}
			prevVer := spec.Version
			spec.ExecState = ai.ExecCanceled
			spec.Version = prevVer + 1
			spec.UpdatedAt = now
			if err := hub.UpsertTargetCASRun(spec, spec.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
				break
			}
		}
	}

	ownerApp := findWindowAppByHubID(winID)
	for _, held := range activeHolders {
		sessID := strings.TrimSpace(held.Entry.SessionID)
		lookupRunID := strings.TrimSpace(held.Entry.RunID)
		if (sessID == "" || lookupRunID == "") && held.Entry.TargetID != "" {
			if spec := hub.Target(held.Entry.TargetID); spec != nil {
				if held.Entry.RunID == "" || spec.RunID == held.Entry.RunID {
					if sessID == "" {
						sessID = strings.TrimSpace(spec.SessionID)
					}
					if lookupRunID == "" {
						lookupRunID = strings.TrimSpace(spec.RunID)
					}
				}
			}
		}

		// Resolve candidate managers in strict priority order:
		// ownerMgr -> liveSlotMgr -> windowHubMgr -> window App's mgrAtomic.
		candidates := make([]*ai.Manager, 0, 4)
		addCandidate := func(m *ai.Manager) {
			if m == nil {
				return
			}
			for _, existing := range candidates {
				if existing == m {
					return
				}
			}
			candidates = append(candidates, m)
		}
		addCandidate(ownerMgr)
		addCandidate(lookupLiveSlotMgr(held.Entry.TargetID, lookupRunID))
		addCandidate(lookupWindowHubMgr(winID))
		if ownerApp != nil {
			addCandidate(ownerApp.ai.mgrAtomic.Load())
		}

		// 1. Prefer liveRunHandle lifecycle coordination (covers the full span
		// from slot reservation before ReplaceTargetRun/UpsertTargetCASRun
		// through backend launch and final unwind).
		handle := lookupLiveRunHandle(held.Entry.TargetID, lookupRunID)
		if handle == nil && held.Entry.RunID != lookupRunID {
			handle = lookupLiveRunHandle(held.Entry.TargetID, held.Entry.RunID)
		}
		if handle != nil {
			canceledPreLaunch, doneCh, handleMgr, handleSessID := handle.requestCancel()
			if ownerApp != nil && held.Entry.TargetID != "" {
				ownerApp.cancelAgentOp("live:" + held.Entry.TargetID)
			}
			if canceledPreLaunch {
				markLiveHolderInterruptedCAS(hub, held.Entry.TargetID, held.Entry.RunID)
				unregisterLiveSlotMgr(held.Entry.TargetID, lookupRunID)
				if held.Entry.RunID != lookupRunID {
					unregisterLiveSlotMgr(held.Entry.TargetID, held.Entry.RunID)
				}
				if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(held.Workdir, held.Entry.TargetID, held.Entry.RunID); ok && nextEntry != nil {
					eCopy := *nextEntry
					go dispatchWokenLiveWriteEntry(hub, nil, held.Workdir, &eCopy)
				}
				continue
			}

			// Handle already entered liveRunLaunching: cancel its turn without
			// disturbing unrelated busy chats (plugin workflows intentionally pass
			// handleSessID == "" and cancel via handle.cancelFunc()), mark
			// ExecStopping, keep the slot held, and wait for BOTH doneCh and
			// SessionExitChan before releasing via CompleteRunAndTakeNext.
			if handleSessID != "" && handleMgr == nil && len(candidates) > 0 {
				handleMgr = candidates[0]
			}
			alreadyDraining := markLiveSlotWindowDraining(held.Entry.TargetID, lookupRunID)
			if handleMgr != nil && handleSessID != "" {
				handleMgr.Cancel(handleSessID)
			}
			markLiveHolderStoppingCAS(hub, held.Entry.TargetID, held.Entry.RunID)
			if !alreadyDraining {
				heldCopy := held
				waitDone := doneCh
				waitMgr := handleMgr
				waitSessID := handleSessID
				unregRunID := lookupRunID
				go func() {
					if waitDone != nil {
						<-waitDone
					}
					if waitMgr != nil && waitSessID != "" {
						<-waitMgr.SessionExitChan(waitSessID)
					}
					markLiveHolderInterruptedCAS(hub, heldCopy.Entry.TargetID, heldCopy.Entry.RunID)
					unregisterLiveSlotMgr(heldCopy.Entry.TargetID, unregRunID)
					if heldCopy.Entry.RunID != unregRunID {
						unregisterLiveSlotMgr(heldCopy.Entry.TargetID, heldCopy.Entry.RunID)
					}
					if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(heldCopy.Workdir, heldCopy.Entry.TargetID, heldCopy.Entry.RunID); ok && nextEntry != nil {
						eCopy := *nextEntry
						dispatchWokenLiveWriteEntry(hub, nil, heldCopy.Workdir, &eCopy)
					}
				}()
			}
			continue
		}

		// 2. Fallback when no liveRunHandle is registered (e.g. synthetic
		// scheduler tests): probe SessionExitChan without TOCTOU.
		var mgr *ai.Manager
		var exitCh <-chan struct{}
		stillRunning := false
		if sessID != "" {
			for _, cand := range candidates {
				ch := cand.SessionExitChan(sessID)
				select {
				case <-ch:
					if mgr == nil {
						mgr = cand
						exitCh = ch
					}
				default:
					mgr = cand
					exitCh = ch
					stillRunning = true
				}
				if stillRunning {
					break
				}
			}
		}

		if ownerApp != nil && held.Entry.TargetID != "" {
			ownerApp.cancelAgentOp("live:" + held.Entry.TargetID)
		}

		if stillRunning && mgr != nil && exitCh != nil {
			alreadyDraining := markLiveSlotWindowDraining(held.Entry.TargetID, lookupRunID)
			mgr.Cancel(sessID)
			markLiveHolderStoppingCAS(hub, held.Entry.TargetID, held.Entry.RunID)
			if !alreadyDraining {
				heldCopy := held
				waitCh := exitCh
				unregRunID := lookupRunID
				go func() {
					<-waitCh
					markLiveHolderInterruptedCAS(hub, heldCopy.Entry.TargetID, heldCopy.Entry.RunID)
					unregisterLiveSlotMgr(heldCopy.Entry.TargetID, unregRunID)
					if heldCopy.Entry.RunID != unregRunID {
						unregisterLiveSlotMgr(heldCopy.Entry.TargetID, heldCopy.Entry.RunID)
					}
					if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(heldCopy.Workdir, heldCopy.Entry.TargetID, heldCopy.Entry.RunID); ok && nextEntry != nil {
						eCopy := *nextEntry
						dispatchWokenLiveWriteEntry(hub, nil, heldCopy.Workdir, &eCopy)
					}
				}()
			}
			continue
		}

		markLiveHolderInterruptedCAS(hub, held.Entry.TargetID, held.Entry.RunID)
		unregisterLiveSlotMgr(held.Entry.TargetID, lookupRunID)
		if held.Entry.RunID != lookupRunID {
			unregisterLiveSlotMgr(held.Entry.TargetID, held.Entry.RunID)
		}
		if nextEntry, ok := hub.Scheduler().CompleteRunAndTakeNext(held.Workdir, held.Entry.TargetID, held.Entry.RunID); ok && nextEntry != nil {
			eCopy := *nextEntry
			go dispatchWokenLiveWriteEntry(hub, nil, held.Workdir, &eCopy)
		}
	}
}

func (a *App) launchWorktreeTargetAsync(spec *ai.TargetSpec, sess *ai.Session, backendID, prompt, repoRoot, branch, wtDir string) {
	mgr := a.ai.mgrAtomic.Load()
	hub := a.appHub()
	if spec == nil || hub == nil {
		return
	}
	targetID := spec.TargetID
	expectedRunID := spec.RunID
	sessID := ""
	if sess != nil {
		sessID = sess.ID
	}
	wantWritable := sessionWantsWritable(mgr, sess, spec)
	ctx, cancel := context.WithCancel(context.Background())
	opKey := "wt:" + targetID
	opSeq := a.registerAgentOpCancel(opKey, cancel)

	go func() {
		defer a.clearAgentOpCancel(opKey, opSeq)
		defer cancel()

		preCur := hub.Target(targetID)
		if ctx.Err() != nil || a.winClosed.Load() ||
			preCur == nil || preCur.RunID != expectedRunID ||
			(preCur.ExecState != ai.ExecRunning && preCur.ExecState != ai.ExecStarting) ||
			ai.EffectiveDeleteAccess(hub, preCur, a.windowID()) != ai.AccessManage ||
			(preCur.Availability != "" && preCur.Availability != ai.AvailAvailable) ||
			(preCur.CleanupState != "" && preCur.CleanupState != ai.CleanupNone) ||
			(preCur.LandState != "" && preCur.LandState != ai.LandNone) ||
			(wantWritable && preCur.Permission == ai.PermReadOnly) {
			markWokenTargetInterruptedCAS(hub, targetID, expectedRunID)
			return
		}

		createCtx, createCancel := context.WithTimeout(ctx, 2*time.Minute)
		repo := git.NewRepo(repoRoot)
		baseSt := gitStatusInDir(createCtx, repoRoot)
		createdDir, err := repo.CreateWorktreeWithOptions(createCtx, git.CreateWorktreeOptions{
			DirPath: wtDir,
			Branch:  branch,
			Base:    "HEAD",
		})
		createCancel()
		if err != nil {
			for attempt := 0; attempt < 3; attempt++ {
				cur := hub.Target(targetID)
				if cur == nil || cur.RunID != expectedRunID {
					break
				}
				prevVer := cur.Version
				if errors.Is(err, context.Canceled) {
					cur.ExecState = ai.ExecCanceled
				} else {
					cur.ExecState = ai.ExecFailed
				}
				cur.Availability = ai.AvailMissing
				cur.Version = prevVer + 1
				cur.UpdatedAt = time.Now()
				if casErr := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); casErr == nil || !errors.Is(casErr, ai.ErrVersionConflict) {
					break
				}
			}
			a.postUI(func() {
				a.notifyToast(a.tr("创建 Worktree 失败", "Worktree Creation Failed"), err.Error(), "error")
			})
			return
		}

		gitDir, instID, stampedBranch, idErr := ai.StampWorktreeInstanceID(createdDir, repoRoot)
		if idErr != nil {
			for attempt := 0; attempt < 3; attempt++ {
				cur := hub.Target(targetID)
				if cur == nil || cur.RunID != expectedRunID {
					break
				}
				prevVer := cur.Version
				cur.ExecState = ai.ExecFailed
				cur.Availability = ai.AvailIdentityMismatch
				cur.Version = prevVer + 1
				cur.UpdatedAt = time.Now()
				if casErr := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); casErr == nil || !errors.Is(casErr, ai.ErrVersionConflict) {
					break
				}
			}
			a.postUI(func() {
				a.notifyToast(a.tr("Worktree 身份校验失败", "Worktree Identity Verification Failed"), idErr.Error(), "error")
			})
			return
		}
		if stampedBranch != "" {
			branch = stampedBranch
		}
		branch = strings.TrimSpace(branch)
		worktreeDetached := branch == ""

		if mgr != nil && sess != nil {
			mgr.UpdateSession(sess.ID, func(s *ai.Session) {
				s.TargetID = targetID
				s.BoundRepoRoot = repoRoot
				s.BoundWorkdir = createdDir
				s.BoundIsWorktree = true
				s.BoundWorktreeGitDir = gitDir
				s.BoundWorktreeInstanceID = instID
				s.BoundWorktreeBranch = branch
				s.BoundWorktreeDetached = worktreeDetached
				s.WorkspaceRoot = createdDir
				s.ScopeRoot = createdDir
			})
		}

		probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
		wtSt := gitStatusInDir(probeCtx, createdDir)
		initialDigest, _ := computeChangesDigestWithStatusChecked(probeCtx, createdDir, nil, wtSt)
		probeCancel()
		baseSHA := strings.TrimSpace(wtSt.HeadSHA)
		if baseSHA == "" {
			baseSHA = strings.TrimSpace(baseSt.HeadSHA)
		}
		casOK := false
		for attempt := 0; attempt < 3; attempt++ {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID != expectedRunID || cur.ExecState.IsTerminal() {
				break
			}
			curWantWritable := sessionWantsWritable(mgr, sess, nil)
			if a.winClosed.Load() ||
				ai.EffectiveDeleteAccess(hub, cur, a.windowID()) != ai.AccessManage ||
				(cur.Availability != "" && cur.Availability != ai.AvailAvailable) ||
				(cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone) ||
				(cur.LandState != "" && cur.LandState != ai.LandNone) ||
				(curWantWritable && cur.Permission == ai.PermReadOnly) {
				break
			}
			prevVer := cur.Version
			cur.Workdir = createdDir
			cur.WorktreeGitDir = gitDir
			cur.WorktreeInstanceID = instID
			cur.Branch = branch
			cur.WorktreeDetached = worktreeDetached
			cur.OriginBaseCommitSHA = baseSHA
			cur.BaseCommitSHA = baseSHA
			cur.HeadCommitSHA = wtSt.HeadSHA
			cur.ChangesDigest = initialDigest
			cur.Availability = ai.AvailAvailable
			cur.ExecState = ai.ExecRunning
			cur.Version = prevVer + 1
			cur.UpdatedAt = time.Now()
			if casErr := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); casErr == nil {
				casOK = true
				break
			} else if !errors.Is(casErr, ai.ErrVersionConflict) {
				break
			}
		}

		latest := hub.Target(targetID)
		postWantWritable := sessionWantsWritable(mgr, sess, nil)
		eligible, _ := a.canLaunchManagedTargetWithPolicy(hub, latest, sessID, createdDir, postWantWritable)
		if !casOK || ctx.Err() != nil || latest == nil || latest.RunID != expectedRunID ||
			(latest.ExecState != ai.ExecRunning && latest.ExecState != ai.ExecStarting) || !eligible {
			markWokenTargetInterruptedCAS(hub, targetID, expectedRunID)
			return
		}

		a.runWorktreeTurnInGoroutine(ctx, hub, mgr, targetID, expectedRunID, sess, backendID, prompt, baseSHA, branch, createdDir)
	}()
}

// launchExistingWorktreeTurnAsync runs an agent turn inside an already-created
// linked worktree (used after promoting a queued Live task to Worktree).
func (a *App) launchExistingWorktreeTurnAsync(spec *ai.TargetSpec, sess *ai.Session, backendID, prompt, baseHeadSHA, branch, createdDir string) {
	a.launchExistingWorktreeTurnAsyncWithMgr(a.ai.mgrAtomic.Load(), spec, sess, backendID, prompt, baseHeadSHA, branch, createdDir)
}

func (a *App) launchExistingWorktreeTurnAsyncWithMgr(mgr *ai.Manager, spec *ai.TargetSpec, sess *ai.Session, backendID, prompt, baseHeadSHA, branch, createdDir string) {
	hub := a.appHub()
	if spec == nil || hub == nil {
		return
	}
	targetID := spec.TargetID
	expectedRunID := spec.RunID
	sessID := ""
	if sess != nil {
		sessID = sess.ID
	}
	ctx, cancel := context.WithCancel(context.Background())
	opKey := "wt:" + targetID
	opSeq := a.registerAgentOpCancel(opKey, cancel)

	go func() {
		defer a.clearAgentOpCancel(opKey, opSeq)
		defer cancel()

		casOK := false
		for attempt := 0; attempt < 3; attempt++ {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID != expectedRunID || cur.ExecState.IsTerminal() {
				break
			}
			wantWritable := sessionWantsWritable(mgr, sess, nil)
			if eligible, _ := a.canLaunchManagedTargetWithPolicy(hub, cur, sessID, createdDir, wantWritable); !eligible {
				break
			}
			prevVer := cur.Version
			cur.ExecState = ai.ExecRunning
			cur.Version = prevVer + 1
			cur.UpdatedAt = time.Now()
			if casErr := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); casErr == nil {
				casOK = true
				break
			} else if !errors.Is(casErr, ai.ErrVersionConflict) {
				break
			}
		}
		latest := hub.Target(targetID)
		eligible, _ := a.canLaunchManagedTargetWithPolicy(hub, latest, sessID, createdDir, sessionWantsWritable(mgr, sess, nil))
		if !casOK || ctx.Err() != nil || latest == nil || latest.RunID != expectedRunID || latest.ExecState != ai.ExecRunning || !eligible {
			markWokenTargetInterruptedCAS(hub, targetID, expectedRunID)
			return
		}
		a.runWorktreeTurnInGoroutine(ctx, hub, mgr, targetID, expectedRunID, sess, backendID, prompt, baseHeadSHA, branch, createdDir)
	}()
}

func (a *App) runWorktreeTurnInGoroutine(
	ctx context.Context,
	hub *ai.Hub,
	mgr *ai.Manager,
	targetID, expectedRunID string,
	sess *ai.Session,
	backendID, prompt, baseHeadSHA, branch, createdDir string,
) {
	sessID := ""
	if sess != nil {
		sessID = sess.ID
	}
	latestBeforeStart := hub.Target(targetID)
	eligibleBeforeStart, _ := a.canLaunchManagedTargetWithPolicy(hub, latestBeforeStart, sessID, createdDir, sessionWantsWritable(mgr, sess, nil))
	if ctx.Err() != nil ||
		latestBeforeStart == nil ||
		latestBeforeStart.RunID != expectedRunID ||
		(latestBeforeStart.ExecState != ai.ExecRunning && latestBeforeStart.ExecState != ai.ExecStarting) ||
		!eligibleBeforeStart {
		markWokenTargetInterruptedCAS(hub, targetID, expectedRunID)
		return
	}

	var runErr error
	if mgr != nil && sess != nil && strings.TrimSpace(prompt) != "" {
		registerActiveTurnRun(sess.ID, targetID, expectedRunID)
		defer unregisterActiveTurnRun(sess.ID, expectedRunID)
		runErr = mgr.SendPromptInWorktreeWait(ctx, sess, backendID, prompt, nil, createdDir)
	}

	// Long cancel drain: keep ExecStopping active until the backend truly exits
	// via SessionExitChan so delete/verify remain blocked while unwinding.
	if errors.Is(runErr, ai.ErrTurnStillStopping) && mgr != nil && sess != nil {
		for attempt := 0; attempt < 3; attempt++ {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID != expectedRunID || cur.ExecState.IsTerminal() {
				break
			}
			prevVer := cur.Version
			cur.ExecState = ai.ExecStopping
			cur.Version = prevVer + 1
			cur.UpdatedAt = time.Now()
			if casErr := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); casErr == nil || !errors.Is(casErr, ai.ErrVersionConflict) {
				break
			}
		}
		<-mgr.SessionExitChan(sess.ID)
	} else if runErr != nil && !errors.Is(runErr, ai.ErrSessionBusy) && mgr != nil && sess != nil {
		<-mgr.SessionExitChan(sess.ID)
	}
	if sess != nil {
		unregisterActiveTurnRun(sess.ID, expectedRunID)
	}

	probeCtx, probeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	finalSt := gitStatusInDir(probeCtx, createdDir)
	ahead := 0
	if baseHeadSHA != "" {
		ahead, _, _ = gitHeadRelationInDir(probeCtx, createdDir, baseHeadSHA)
	}
	touched := collectStatusRelPaths(finalSt)
	digest, _ := computeChangesDigestWithStatusChecked(probeCtx, createdDir, nil, finalSt)
	probeCancel()

	for attempt := 0; attempt < 3; attempt++ {
		cur := hub.Target(targetID)
		if cur == nil || cur.RunID != expectedRunID || cur.ExecState.IsTerminal() {
			break
		}
		prevVer := cur.Version
		if finalSt.HeadSHA != "" {
			cur.HeadCommitSHA = finalSt.HeadSHA
		}
		cur.UncommittedCount = len(finalSt.Staged) + countTrackedUnstaged(finalSt.Unstaged)
		cur.UntrackedCount = countUntracked(finalSt.Unstaged)
		cur.UnmergedCommits = ahead
		cur.TouchedFiles = touched
		cur.ChangesDigest = digest
		switch {
		case runErr == nil:
			cur.ExecState = ai.ExecCompleted
		case errors.Is(runErr, ai.ErrTurnStillStopping), errors.Is(runErr, context.Canceled):
			cur.ExecState = ai.ExecCanceled
		default:
			cur.ExecState = ai.ExecFailed
		}
		cur.Version = prevVer + 1
		cur.UpdatedAt = time.Now()
		if casErr := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); casErr == nil || !errors.Is(casErr, ai.ErrVersionConflict) {
			break
		}
	}

	a.postUI(func() {
		a.ai.sessionsDirty.Store(true)
		for _, rt := range a.agents.reviewTabs {
			if rt != nil && rt.targetID == targetID && (rt.runID == "" || rt.runID == expectedRunID) {
				rt.workdir = createdDir
				rt.branch = branch
				if baseHeadSHA != "" && rt.diffBaseSHA == "" {
					rt.diffBaseSHA = baseHeadSHA
				}
				a.refreshAgentReviewContext(rt)
			}
		}
	})
}

func collectStatusRelPaths(st git.StatusSnapshot) []string {
	seen := map[string]bool{}
	var out []string
	add := func(list []git.FileStatus) {
		for _, f := range list {
			p := filepath.ToSlash(nonEmptyFSPath(f.RelPath))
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

func countTrackedUnstaged(list []git.FileStatus) int {
	n := 0
	for _, f := range list {
		if f.Code != "?" && f.Code != "U" {
			n++
		}
	}
	return n
}

func countUntracked(list []git.FileStatus) int {
	n := 0
	for _, f := range list {
		if f.Code == "?" || f.Code == "U" {
			n++
		}
	}
	return n
}

const (
	maxDigestFileBytes = 64 << 20 // 64 MiB streaming cap
	maxDigestEntries   = 2000
)

type digestScanBudget struct {
	entries    int
	bytes      int64
	maxEntries int
	maxBytes   int64
	incomplete bool
}

func newDigestScanBudget() *digestScanBudget {
	return &digestScanBudget{
		maxEntries: maxDigestEntries,
		maxBytes:   maxDigestFileBytes,
	}
}

func hashDiskPathInto(h io.Writer, rootDir, relPath string, budget *digestScanBudget) {
	if budget == nil {
		budget = newDigestScanBudget()
	}
	cleanRel := filepath.ToSlash(filepath.Clean(nonEmptyFSPath(relPath)))
	fullPath := filepath.Join(rootDir, filepath.FromSlash(cleanRel))
	info, err := os.Lstat(fullPath)
	if err != nil {
		if !os.IsNotExist(err) {
			budget.incomplete = true
		}
		fmt.Fprintf(h, "|PATH:%s:ERR:%v\n", cleanRel, os.IsNotExist(err))
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if budget.entries >= budget.maxEntries {
			budget.incomplete = true
			return
		}
		budget.entries++
		target, linkErr := os.Readlink(fullPath)
		if linkErr != nil {
			budget.incomplete = true
			fmt.Fprintf(h, "|SYMLINK:%s:ERR:%v\n", cleanRel, linkErr)
			return
		}
		fmt.Fprintf(h, "|SYMLINK:%s->%s\n", cleanRel, target)
		return
	}
	if info.IsDir() {
		fmt.Fprintf(h, "|DIR:%s\n", cleanRel)
		var subFiles []string
		_ = filepath.WalkDir(fullPath, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				budget.incomplete = true
				return nil
			}
			if d.IsDir() {
				if d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if rel, rErr := filepath.Rel(rootDir, p); rErr == nil {
				subFiles = append(subFiles, filepath.ToSlash(rel))
			} else {
				budget.incomplete = true
			}
			if budget.entries+len(subFiles) > budget.maxEntries {
				budget.incomplete = true
				return fs.SkipAll
			}
			return nil
		})
		sort.Strings(subFiles)
		for _, sf := range subFiles {
			hashRegularFileInto(h, rootDir, sf, budget)
			if budget.incomplete && budget.entries >= budget.maxEntries {
				break
			}
		}
		return
	}
	hashRegularFileInto(h, rootDir, cleanRel, budget)
}

func hashRegularFileInto(h io.Writer, rootDir, relSlash string, budget *digestScanBudget) {
	if budget == nil {
		budget = newDigestScanBudget()
	}
	if budget.entries >= budget.maxEntries {
		budget.incomplete = true
		return
	}
	budget.entries++

	fullPath := filepath.Join(rootDir, filepath.FromSlash(relSlash))
	info, err := os.Lstat(fullPath)
	if err != nil {
		if !os.IsNotExist(err) {
			budget.incomplete = true
			fmt.Fprintf(h, "|FILE:%s:STATERR:%v\n", relSlash, err)
			return
		}
		fmt.Fprintf(h, "|FILE:%s:ABSENT\n", relSlash)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, linkErr := os.Readlink(fullPath)
		if linkErr != nil {
			budget.incomplete = true
			fmt.Fprintf(h, "|SYMLINK:%s:ERR:%v\n", relSlash, linkErr)
			return
		}
		fmt.Fprintf(h, "|SYMLINK:%s->%s\n", relSlash, target)
		return
	}
	fmt.Fprintf(h, "|FILE:%s:SZ:%d:", relSlash, info.Size())
	f, err := os.Open(fullPath)
	if err != nil {
		budget.incomplete = true
		fmt.Fprintf(h, "OPENERR:%v\n", err)
		return
	}
	defer f.Close()
	rem := budget.maxBytes - budget.bytes
	if rem <= 0 || info.Size() > rem {
		budget.incomplete = true
		if rem > 0 {
			n, _ := io.CopyN(h, f, rem)
			budget.bytes += n
		}
		fmt.Fprintf(h, ":TRUNCATED:MT:%d\n", info.ModTime().UnixNano())
		return
	}
	n, copyErr := io.Copy(h, io.LimitReader(f, rem+1))
	budget.bytes += n
	if copyErr != nil || n > rem {
		budget.incomplete = true
	}
	_, _ = io.WriteString(h, "\n")
}

// computeChangesDigest hashes HEAD, branch, and the actual bytes of every
// staged (index + disk), unstaged, conflicted, and untracked file under dir.
func computeChangesDigest(ctx context.Context, dir string) string {
	digest, _ := computeChangesDigestChecked(ctx, dir)
	return digest
}

func computeChangesDigestChecked(ctx context.Context, dir string) (string, bool) {
	dir = nonEmptyFSPath(dir)
	if dir == "" {
		return "", false
	}
	st := gitStatusInDir(ctx, dir)
	return computeChangesDigestWithStatusChecked(ctx, dir, nil, st)
}

func computeChangesDigestWithStatus(ctx context.Context, dir string, repo *git.Repo, st git.StatusSnapshot) string {
	digest, _ := computeChangesDigestWithStatusChecked(ctx, dir, repo, st)
	return digest
}

func computeChangesDigestWithStatusChecked(ctx context.Context, dir string, repo *git.Repo, st git.StatusSnapshot) (string, bool) {
	h := sha256.New()
	budget := newDigestScanBudget()
	fmt.Fprintf(h, "HEAD:%s\nBRANCH:%s\nISREPO:%v\n", st.HeadSHA, st.Branch, st.IsRepo)
	if st.IsRepo {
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
		for _, f := range sortStatus(st.Conflicts) {
			fmt.Fprintf(h, "C:%s:%s\n", f.Code, f.RelPath)
			hashDiskPathInto(h, dir, f.RelPath, budget)
		}
		for _, f := range sortStatus(st.Staged) {
			fmt.Fprintf(h, "S:%s:%s\n", f.Code, f.RelPath)
			if f.Code != "D" {
				if idxContent, err := gitShowIndexFileInDir(ctx, dir, f.RelPath); err == nil {
					fmt.Fprintf(h, "IDX:%d:%s\n", len(idxContent), idxContent)
				} else {
					budget.incomplete = true
				}
			}
			hashDiskPathInto(h, dir, f.RelPath, budget)
		}
		for _, f := range sortStatus(st.Unstaged) {
			fmt.Fprintf(h, "U:%s:%s\n", f.Code, f.RelPath)
			hashDiskPathInto(h, dir, f.RelPath, budget)
		}
		return hex.EncodeToString(h.Sum(nil)), budget.incomplete
	}

	// Non-git directory fallback: hash sorted file contents so mid-run edits still invalidate verification.
	var files []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			budget.incomplete = true
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if rel, rErr := filepath.Rel(dir, p); rErr == nil {
			files = append(files, filepath.ToSlash(rel))
		} else {
			budget.incomplete = true
		}
		if len(files) > budget.maxEntries {
			budget.incomplete = true
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(files)
	for _, rel := range files {
		hashRegularFileInto(h, dir, rel, budget)
	}
	return hex.EncodeToString(h.Sum(nil)), budget.incomplete
}

// scanWorktreeIgnoredFiles enumerates and hashes every git-ignored file and
// directory under workdir (up to 2,000 entries / 64 MiB). Any git failure,
// filesystem read error, or cap overflow returns incomplete=true so safe
// worktree deletion fails closed.
func scanWorktreeIgnoredFiles(ctx context.Context, workdir string) (count int, digest string, incomplete bool) {
	workdir = nonEmptyFSPath(workdir)
	if workdir == "" {
		return 0, "", true
	}
	cmd := exec.CommandContext(ctx, "git", "-C", workdir, "--no-optional-locks", "-c", "core.quotepath=false", "status", "--ignored=matching", "--porcelain=v1", "-z")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return 0, "", true
	}

	seen := make(map[string]bool)
	var ignoredEntries []string
	tokens := strings.Split(stdout.String(), "\x00")
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 3 {
			continue
		}
		xy := tok[:2]
		rawPath := tok[3:]
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++
		}
		if xy != "!!" {
			continue
		}
		cleanRel := filepath.ToSlash(filepath.Clean(strings.TrimSuffix(rawPath, "/")))
		if cleanRel == "" || cleanRel == "." || cleanRel == ".git" || strings.HasPrefix(cleanRel, ".git/") || seen[cleanRel] {
			continue
		}
		seen[cleanRel] = true
		ignoredEntries = append(ignoredEntries, cleanRel)
	}
	sort.Strings(ignoredEntries)

	if len(ignoredEntries) == 0 {
		return 0, "", false
	}

	h := sha256.New()
	budget := newDigestScanBudget()
	for _, rel := range ignoredEntries {
		fullPath := filepath.Join(workdir, filepath.FromSlash(rel))
		info, err := os.Lstat(fullPath)
		if err != nil {
			if !os.IsNotExist(err) {
				budget.incomplete = true
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			count++
			hashRegularFileInto(h, workdir, rel, budget)
			continue
		}
		if info.IsDir() {
			fmt.Fprintf(h, "|IGN-DIR:%s\n", rel)
			var subFiles []string
			_ = filepath.WalkDir(fullPath, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					budget.incomplete = true
					return nil
				}
				if d.IsDir() {
					if d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				subRel, rErr := filepath.Rel(workdir, p)
				if rErr != nil {
					budget.incomplete = true
					return nil
				}
				subFiles = append(subFiles, filepath.ToSlash(subRel))
				if count+len(subFiles) > budget.maxEntries {
					budget.incomplete = true
					return fs.SkipAll
				}
				return nil
			})
			sort.Strings(subFiles)
			if len(subFiles) == 0 {
				if budget.entries >= budget.maxEntries {
					budget.incomplete = true
				} else {
					budget.entries++
					count++
					fmt.Fprintf(h, "|IGN-EMPTY-DIR:%s\n", rel)
				}
			} else {
				for _, sf := range subFiles {
					count++
					hashRegularFileInto(h, workdir, sf, budget)
				}
			}
			continue
		}
		count++
		hashRegularFileInto(h, workdir, rel, budget)
	}
	if count == 0 && !budget.incomplete {
		return 0, "", false
	}
	return count, hex.EncodeToString(h.Sum(nil)), budget.incomplete
}

func pathIsWithinCanonicalDir(baseDir, candidate string) bool {
	base := git.CanonicalPath(baseDir)
	cand := git.CanonicalPath(candidate)
	if base == "" || cand == "" {
		return false
	}
	if git.SamePath(base, cand) {
		return true
	}
	rel, err := filepath.Rel(base, cand)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	return rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}

func (a *App) allLiveWindowApps() []*App {
	var list []*App
	if snapshotWindowAppsHook != nil {
		list = snapshotWindowAppsHook()
	} else {
		list = snapshotWindowApps()
	}
	seen := make(map[*App]bool, len(list)+1)
	out := make([]*App, 0, len(list)+1)
	for _, w := range list {
		if w != nil && !w.winClosed.Load() && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	if a != nil && !a.winClosed.Load() && !seen[a] {
		out = append(out, a)
	}
	return out
}

func (a *App) isWorktreeOccupied(spec *ai.TargetSpec) bool {
	return a.isWorktreeOccupiedInMode(spec, true)
}

func (a *App) isWorktreeOccupiedInMode(spec *ai.TargetSpec, onUIThread bool) bool {
	if a == nil || spec == nil {
		return false
	}
	if spec.ExecState.IsActive() {
		return true
	}
	if spec.VerifyState == ai.VerifyVerifying {
		return true
	}

	wtDir := nonEmptyFSPath(spec.Workdir)
	hub := a.appHub()
	candidateSessionIDs := make(map[string]bool)
	if strings.TrimSpace(spec.SessionID) != "" {
		candidateSessionIDs[strings.TrimSpace(spec.SessionID)] = true
	}
	if hub != nil {
		for _, other := range hub.Targets() {
			if other == nil || other.TargetID == spec.TargetID {
				continue
			}
			sameWT := wtDir != "" && nonEmptyFSPath(other.Workdir) != "" &&
				(sameWorkspaceDir(other.Workdir, wtDir) || pathIsWithinCanonicalDir(wtDir, other.Workdir))
			if sameWT {
				if other.ExecState.IsActive() || other.VerifyState == ai.VerifyVerifying {
					return true
				}
				if sid := strings.TrimSpace(other.SessionID); sid != "" {
					candidateSessionIDs[sid] = true
				}
			}
		}
	}

	for _, w := range a.allLiveWindowApps() {
		if w.hasActiveVerifyTarget(spec.TargetID, wtDir) {
			return true
		}
		if mgr := w.ai.mgrAtomic.Load(); mgr != nil {
			for sid := range candidateSessionIDs {
				if mgr.IsRunning(sid) {
					return true
				}
			}
			if wtDir != "" && mgr.AnyRunning() {
				checkSession := func(sid string) bool {
					sid = strings.TrimSpace(sid)
					if sid == "" {
						return false
					}
					snap, isRun, _, ok := mgr.SnapshotSession(sid)
					if !ok || !isRun {
						return false
					}
					return (snap.BoundWorkdir != "" && pathIsWithinCanonicalDir(wtDir, snap.BoundWorkdir)) ||
						(snap.WorkspaceRoot != "" && pathIsWithinCanonicalDir(wtDir, snap.WorkspaceRoot)) ||
						(snap.ScopeRoot != "" && pathIsWithinCanonicalDir(wtDir, snap.ScopeRoot))
				}
				if onUIThread && checkSession(w.ai.activeID) {
					return true
				}
				if st := mgr.Store(); st != nil {
					for _, sum := range st.List("", "") {
						if checkSession(sum.ID) {
							return true
						}
					}
				}
				for _, ap := range mgr.AllPendingApprovals() {
					if checkSession(ap.SessionID) {
						return true
					}
				}
				for _, q := range mgr.AllPendingQuestions() {
					if checkSession(q.SessionID) {
						return true
					}
				}
			}
		}
		if onUIThread {
			for _, rt := range w.agents.reviewTabs {
				if rt == nil || !rt.verifying {
					continue
				}
				if rt.targetID == spec.TargetID || (wtDir != "" && rt.workdir != "" && pathIsWithinCanonicalDir(wtDir, rt.workdir)) {
					return true
				}
			}
			if wtDir != "" {
				for _, ts := range w.termSessions {
					if ts == nil || ts.exited.Load() || ts.term == nil {
						continue
					}
					if cwd := nonEmptyFSPath(ts.term.Dir()); cwd != "" && pathIsWithinCanonicalDir(wtDir, cwd) {
						return true
					}
				}
			}
		}
	}
	return false
}

func verifyWorktreeIdentityForDelete(ctx context.Context, repoRoot, wtDir, expectedGitDir, expectedInstanceID, expectedBranch string, expectDetached bool) (resolvedGitDir, actualInstanceID, actualBranch string, locked bool, err error) {
	wtDir = nonEmptyFSPath(wtDir)
	repoRoot = nonEmptyFSPath(repoRoot)
	if wtDir == "" || repoRoot == "" {
		return "", "", "", false, fmt.Errorf("worktree or repository path is empty")
	}
	if git.SamePath(repoRoot, wtDir) {
		return "", "", "", false, fmt.Errorf("worktree path matches main repository root")
	}
	resolvedGitDir, actualInstanceID, actualBranch, err = ai.VerifyWorktreeInstanceFull(wtDir, repoRoot, expectedGitDir, expectedInstanceID, expectedBranch, expectDetached)
	if err != nil {
		return "", "", "", false, err
	}
	mainRepo := git.NewRepo(repoRoot)
	if !gitIsRepoInDir(ctx, repoRoot) {
		return "", "", "", false, fmt.Errorf("repository root %s is not a valid git repository", repoRoot)
	}
	for _, wt := range mainRepo.Worktrees(ctx) {
		if git.SamePath(wt.CanonicalPath, wtDir) || git.SamePath(wt.Path, wtDir) {
			if wt.Main {
				return "", "", "", false, fmt.Errorf("refusing to delete main repository checkout")
			}
			return resolvedGitDir, actualInstanceID, actualBranch, wt.Locked, nil
		}
	}
	return "", "", "", false, fmt.Errorf("worktree %s does not belong to repository %s", wtDir, repoRoot)
}

func (a *App) inspectLiveWorktreeSnapshot(ctx context.Context, spec *ai.TargetSpec) (ai.LiveWorktreeSnapshot, error) {
	return a.inspectLiveWorktreeSnapshotInMode(ctx, spec, true)
}

func (a *App) inspectLiveWorktreeSnapshotInMode(ctx context.Context, spec *ai.TargetSpec, onUIThread bool) (ai.LiveWorktreeSnapshot, error) {
	if spec == nil {
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailIdentityMismatch}, fmt.Errorf("target spec is nil")
	}
	occupied := a.isWorktreeOccupiedInMode(spec, onUIThread)
	wtDir := nonEmptyFSPath(spec.Workdir)
	if wtDir == "" {
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailMissing, Occupied: occupied}, nil
	}
	info, statErr := os.Stat(wtDir)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return ai.LiveWorktreeSnapshot{Availability: ai.AvailMissing, Occupied: occupied}, nil
		}
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailIdentityMismatch, Occupied: occupied}, statErr
	}
	if !info.IsDir() {
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailIdentityMismatch, Occupied: occupied}, fmt.Errorf("worktree path %s is not a directory", wtDir)
	}
	if ai.HasPendingRebindTx(spec) {
		return ai.LiveWorktreeSnapshot{Availability: spec.Availability, Occupied: occupied},
			fmt.Errorf("%w: 工作树重绑尚未完成提交，当前仅可只读查看", ai.ErrDeleteWorktreeNotAllowed)
	}
	if ai.IsLegacyUnstampedWorktreeTarget(spec) {
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailIdentityMismatch, Occupied: occupied},
			fmt.Errorf("%w: 历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑", ai.ErrDeleteWorktreeNotAllowed)
	}

	_, actualInstID, _, locked, idErr := verifyWorktreeIdentityForDelete(ctx, spec.RepoCanonicalID, wtDir, spec.WorktreeGitDir, spec.WorktreeInstanceID, spec.Branch, spec.WorktreeDetached)
	if idErr != nil {
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailIdentityMismatch, Occupied: occupied}, idErr
	}

	st := gitStatusInDir(ctx, wtDir)
	if !st.IsRepo {
		return ai.LiveWorktreeSnapshot{Availability: ai.AvailIdentityMismatch, Occupied: occupied}, fmt.Errorf("unable to read git status in %s", wtDir)
	}
	baseRef := strings.TrimSpace(spec.EffectiveDiffBaseSHA())
	if baseRef == "" && nonEmptyFSPath(spec.RepoCanonicalID) != "" {
		if baseSt := gitStatusInDir(ctx, spec.RepoCanonicalID); baseSt.IsRepo && baseSt.HeadSHA != "" {
			baseRef = baseSt.HeadSHA
		}
	}
	unmerged := 0
	if baseRef != "" {
		if ahead, _, ok := gitHeadRelationInDir(ctx, wtDir, baseRef); ok {
			unmerged = ahead
		}
	}
	avail := ai.AvailAvailable
	if locked {
		avail = ai.AvailLocked
	}
	statusDigest, digestIncomplete := computeChangesDigestWithStatusChecked(ctx, wtDir, nil, st)
	ignoredCount, ignoredDigest, ignoredIncomplete := scanWorktreeIgnoredFiles(ctx, wtDir)
	return ai.LiveWorktreeSnapshot{
		Availability:       avail,
		WorktreeInstanceID: actualInstID,
		HeadSHA:            st.HeadSHA,
		Branch:             st.Branch,
		StatusDigest:       statusDigest,
		UncommittedCount:   len(st.Staged) + countTrackedUnstaged(st.Unstaged),
		UntrackedCount:     countUntracked(st.Unstaged),
		UnmergedCommits:    unmerged,
		Occupied:           occupied,
		IgnoredCount:       ignoredCount,
		IgnoredDigest:      ignoredDigest,
		ScanIncomplete:     digestIncomplete || ignoredIncomplete,
	}, nil
}

func (a *App) syncTargetWithLiveWorktree(spec *ai.TargetSpec, live ai.LiveWorktreeSnapshot) *ai.TargetSpec {
	if spec == nil || ai.HasPendingRebindTx(spec) {
		return spec
	}
	updated := spec.Clone()
	changed := false
	if live.Availability != "" && updated.Availability != live.Availability {
		updated.Availability = live.Availability
		changed = true
	}
	if live.Availability == ai.AvailAvailable {
		// NEVER overwrite a non-empty spec.Branch or a confirmed detached HEAD
		// with a mismatched live branch.
		liveBranch := strings.TrimSpace(live.Branch)
		if liveBranch == "(detached)" {
			liveBranch = ""
		}
		if !updated.WorktreeDetached && updated.Branch == "" && liveBranch != "" {
			updated.Branch = liveBranch
			changed = true
		}
		if live.HeadSHA != "" && updated.HeadCommitSHA != live.HeadSHA {
			updated.HeadCommitSHA = live.HeadSHA
			changed = true
		}
		if updated.ChangesDigest != live.StatusDigest {
			updated.ChangesDigest = live.StatusDigest
			changed = true
		}
	}
	if live.Availability != ai.AvailIdentityMismatch {
		if updated.UncommittedCount != live.UncommittedCount {
			updated.UncommittedCount = live.UncommittedCount
			changed = true
		}
		if updated.UntrackedCount != live.UntrackedCount {
			updated.UntrackedCount = live.UntrackedCount
			changed = true
		}
		if updated.UnmergedCommits != live.UnmergedCommits {
			updated.UnmergedCommits = live.UnmergedCommits
			changed = true
		}
	}
	if !changed {
		return spec
	}
	prevVer := spec.Version
	updated.Version = prevVer + 1
	updated.UpdatedAt = time.Now()
	if err := a.appHub().UpsertTargetCASRun(updated, spec.RunID, prevVer); err == nil {
		return updated
	}
	if latest := a.appHub().Target(spec.TargetID); latest != nil {
		return latest
	}
	return updated
}

func (a *App) openDeleteWorktreeModal(targetID string) {
	hub := a.appHub()
	spec := hub.Target(targetID)
	if spec != nil && spec.VerifyState == ai.VerifyVerifying && strings.TrimSpace(spec.ActiveVerifyOpID) != "" {
		spec = reclaimExitedVerifyOp(hub, targetID)
	}
	if spec == nil {
		return
	}
	if ai.HasPendingRebindTx(spec) {
		a.notifyToast(
			a.tr("当前状态不可删除工作树", "Cannot Delete Worktree"),
			a.tr("工作树重绑尚未完成提交，当前仅可只读查看", "Worktree rebind transaction is pending commit; read-only view only."),
			"warning",
		)
		return
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	live, inspectErr := a.inspectLiveWorktreeSnapshot(probeCtx, spec)
	probeCancel()

	if ai.IsLegacyUnstampedWorktreeTarget(spec) {
		// Legacy unstamped worktree targets may ONLY clean up metadata when the
		// directory is confirmed missing on disk; NEVER populate deleteConfirm's
		// WorktreeInstanceID from disk and NEVER delete an on-disk directory.
		if live.Availability != ai.AvailMissing || strings.TrimSpace(live.WorktreeInstanceID) != "" {
			a.notifyToast(
				a.tr("当前状态不可删除工作树", "Cannot Delete Worktree"),
				a.tr("历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑", "Legacy worktree target is missing its original instance ID; directory deletion is blocked until rebound."),
				"warning",
			)
			return
		}
		spec = a.syncTargetWithLiveWorktree(spec, live)
		if spec.Availability != ai.AvailMissing {
			a.notifyToast(
				a.tr("当前状态不可删除工作树", "Cannot Delete Worktree"),
				a.tr("历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑", "Legacy worktree target is missing its original instance ID; directory deletion is blocked until rebound."),
				"warning",
			)
			return
		}
	} else {
		spec = a.syncTargetWithLiveWorktree(spec, live)
	}
	access := ai.EffectiveDeleteAccess(hub, spec, a.windowID())
	if !ai.CanDeleteWorktree(spec, access) {
		msg := a.tr("请确认任务已停止且当前窗口同时拥有仓库与工作树管理权限。", "Ensure the task is finished and this window owns both the repository and worktree.")
		if inspectErr != nil {
			msg = inspectErr.Error()
		}
		a.notifyToast(a.tr("当前状态不可删除工作树", "Cannot Delete Worktree"), msg, "warning")
		return
	}
	if live.Occupied {
		a.notifyToast(
			a.tr("工作树正在被占用", "Worktree Is Occupied"),
			a.tr("请先停止正在运行的任务、验证或位于该目录的终端，再尝试删除。", "Stop any running task, verification, or terminal inside this worktree before deleting."),
			"warning",
		)
		return
	}
	a.agents.deleteTargetID = spec.TargetID
	a.agents.deleteBranch = false
	a.agents.deleteConfirm = ai.NewDeleteWorktreeConfirmationWithLive(spec, false, live)
	a.agents.deleteErr = ""
	a.agents.deleteBusy = false
	a.agents.deleteModalOpen = true
}

func (a *App) deleteWorktreeModalView(c *ui.Context, p theme.Palette) {
	if !a.agents.deleteModalOpen {
		return
	}
	hub := a.appHub()
	spec := hub.Target(a.agents.deleteTargetID)
	if spec == nil {
		a.agents.deleteModalOpen = false
		return
	}
	access := ai.EffectiveDeleteAccess(hub, spec, a.windowID())
	scanIncomplete := a.agents.deleteConfirm.ScanIncomplete
	isMissing := spec.Availability == ai.AvailMissing || a.agents.deleteConfirm.Availability == ai.AvailMissing
	eligible := ai.CanDeleteWorktree(spec, access) && !a.agents.deleteConfirm.CapturedOccupied && !scanIncomplete &&
		!(ai.IsLegacyUnstampedWorktreeTarget(spec) && (!isMissing || spec.Availability != ai.AvailMissing))
	if isMissing {
		a.agents.deleteBranch = false
	}

	wincDialog(c, p, &a.agents.deleteModalOpen, 460, 0, true, func() {
		ui.Column(c.Key("agents-del-wt-modal")).FillWidth().Children(func() {
			ui.Row(c).Height(40).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconClear, 14, p.Error)
				ui.Text(c, a.tr("删除工作树", "Delete Worktree")).FontSize(13).Bold().TextColor(p.Text).Grow(1)
				if wincIconBtn(c, p, "agents-del-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.agents.deleteModalOpen = false
				}
			})

			ui.Column(c).Padding(16).Gap(10).FillWidth().Children(func() {
				// Target identity summary
				ui.Column(c).FillWidth().Padding(10, 12).Gap(3).Radius(6).
					Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						theme.DrawIcon(c, theme.IconFolder, 13, p.TextMuted)
						ui.Text(c, spec.Title).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if spec.Branch != "" {
							ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(p.Accent.Alpha(0.14)).Children(func() {
								ui.Text(c, spec.Branch).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
							})
						}
					})
					if spec.Workdir != "" {
						ui.Text(c, spec.Workdir).FontSize(11).TextColor(p.TextDim).SingleLine().Ellipsis("…")
					}
				})

				if isMissing {
					// AvailMissing: metadata-only cleanup warning and OMIT the branch deletion checkbox!
					ui.Row(c.Key("agents-del-missing-warn")).FillWidth().Padding(9, 11).Gap(8).Radius(6).AlignItems(ui.Start).
						Background(p.Warning.Alpha(0.12)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.36)).Children(func() {
						theme.DrawIcon(c, theme.IconAlert, 15, p.Warning)
						ui.Text(c, a.tr(
							"工作树目录已缺失，本次仅清理任务元数据。无法核实分支安全状态，不会删除本地分支。",
							"Worktree directory is missing; this performs metadata-only cleanup. Branch deletion is unavailable.",
						)).FontSize(11.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
					})
				} else {
					// AvailAvailable: show freshly captured counts + optional deleteBranch checkbox (default false)
					ui.Row(c.Key("agents-del-counts")).FillWidth().Padding(9, 11).Gap(12).Radius(6).
						Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Textf(c, a.tr("未提交修改: %d", "Uncommitted: %d"), a.agents.deleteConfirm.UncommittedCount).FontSize(11).TextColor(p.TextMuted).SingleLine()
						ui.Textf(c, a.tr("未跟踪文件: %d", "Untracked: %d"), a.agents.deleteConfirm.UntrackedCount).FontSize(11).TextColor(p.TextMuted).SingleLine()
						ui.Textf(c, a.tr("未合并提交: %d", "Unmerged commits: %d"), a.agents.deleteConfirm.UnmergedCommits).FontSize(11).TextColor(p.TextMuted).SingleLine()
					})

					if a.agents.deleteConfirm.IgnoredCount > 0 {
						ui.Row(c.Key("agents-del-ignored-warn")).FillWidth().Padding(9, 11).Gap(8).Radius(6).AlignItems(ui.Start).
							Background(p.Warning.Alpha(0.12)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.36)).Children(func() {
							theme.DrawIcon(c, theme.IconAlert, 15, p.Warning)
							ui.Textf(c, a.tr(
								"包含 %d 个被 Git 忽略的本地文件，删除工作树将一并移除",
								"Contains %d Git-ignored local file(s) that will be permanently removed with the worktree",
							), a.agents.deleteConfirm.IgnoredCount).FontSize(11.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
						})
					}

					if spec.Branch != "" {
						ui.Checkbox(c.Key("agents-del-branch-chk"), &a.agents.deleteBranch,
							fmt.Sprintf(a.tr("同时删除关联分支 (%s)", "Also delete associated branch (%s)"), spec.Branch))
					}
				}

				if scanIncomplete {
					ui.Row(c.Key("agents-del-scan-incomplete")).FillWidth().Padding(9, 11).Gap(8).Radius(6).AlignItems(ui.Start).
						Background(p.Error.Alpha(0.10)).BorderWidth(1).BorderColor(p.Error.Alpha(0.32)).Children(func() {
						theme.DrawIcon(c, theme.IconErrorCircle, 15, p.Error)
						ui.Text(c, a.tr(
							"工作树文件扫描不完整，禁止删除。请手动检查工作树目录。",
							"Worktree file scan is incomplete; deletion is blocked. Please inspect the directory manually.",
						)).FontSize(11.5).TextColor(p.Error).Grow(1).MinWidth(0).Wrap()
					})
				} else if !eligible {
					ui.Text(c, a.tr("当前目标状态或窗口权限已变化，无法执行删除。", "Target state or window ownership changed and is no longer eligible for deletion.")).
						FontSize(11).TextColor(p.Error).Wrap()
				}
				if a.agents.deleteErr != "" {
					ui.Text(c, a.agents.deleteErr).FontSize(11).TextColor(p.Error).Wrap()
				}

				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Padding(4, 0, 0, 0).Children(func() {
					if wincPillBtn(c, p, "agents-del-cancel", a.tr("取消", "Cancel"), false) {
						a.agents.deleteModalOpen = false
					}
					confirmLbl := a.tr("确认删除工作树", "Delete Worktree")
					if isMissing {
						confirmLbl = a.tr("确认清理元数据", "Clean Metadata")
					}
					if eligible && !a.agents.deleteBusy {
						if wincDangerBtn(c, p, "agents-del-confirm", confirmLbl) {
							a.confirmDeleteAgentWorktree()
						}
					}
				})
			})
		})
	})
}

func validatePostCASDeleteSnapshot(postAccess ai.ReviewAccess, confirm ai.DeleteWorktreeConfirmation, postLive ai.LiveWorktreeSnapshot) error {
	if postAccess != ai.AccessManage {
		return fmt.Errorf("%w: worktree or repository ownership changed after entering CleanupPending", ai.ErrDeleteWorktreeNotAllowed)
	}
	if postLive.Occupied {
		return fmt.Errorf("%w: worktree became occupied after entering CleanupPending", ai.ErrDeleteWorktreeNotAllowed)
	}
	if postLive.ScanIncomplete || confirm.ScanIncomplete {
		return fmt.Errorf("%w: 工作树文件扫描不完整，禁止删除", ai.ErrDeleteWorktreeNotAllowed)
	}
	if postLive.Availability != confirm.Availability {
		return fmt.Errorf("%w: live availability changed (%s -> %s)", ai.ErrDeleteWorktreeMismatch, confirm.Availability, postLive.Availability)
	}
	if postLive.Availability != ai.AvailMissing || strings.TrimSpace(postLive.WorktreeInstanceID) != "" {
		if strings.TrimSpace(confirm.WorktreeInstanceID) == "" || strings.TrimSpace(postLive.WorktreeInstanceID) != strings.TrimSpace(confirm.WorktreeInstanceID) {
			return fmt.Errorf("%w: 工作树实例标识缺失或已变化，可能已被重建，请重新审阅", ai.ErrDeleteWorktreeMismatch)
		}
	}
	if postLive.HeadSHA != confirm.CapturedHeadSHA {
		return fmt.Errorf("%w: live HEAD changed (%s -> %s)", ai.ErrDeleteWorktreeMismatch, confirm.CapturedHeadSHA, postLive.HeadSHA)
	}
	if postLive.Branch != confirm.CapturedBranch {
		return fmt.Errorf("%w: live branch changed (%s -> %s)", ai.ErrDeleteWorktreeMismatch, confirm.CapturedBranch, postLive.Branch)
	}
	if postLive.StatusDigest != confirm.CapturedStatusDigest {
		return fmt.Errorf("%w: live status digest changed", ai.ErrDeleteWorktreeMismatch)
	}
	if postLive.UncommittedCount != confirm.UncommittedCount {
		return fmt.Errorf("%w: live uncommitted_count changed (%d -> %d)", ai.ErrDeleteWorktreeMismatch, confirm.UncommittedCount, postLive.UncommittedCount)
	}
	if postLive.UntrackedCount != confirm.UntrackedCount {
		return fmt.Errorf("%w: live untracked_count changed (%d -> %d)", ai.ErrDeleteWorktreeMismatch, confirm.UntrackedCount, postLive.UntrackedCount)
	}
	if postLive.UnmergedCommits != confirm.UnmergedCommits {
		return fmt.Errorf("%w: live unmerged_commits changed (%d -> %d)", ai.ErrDeleteWorktreeMismatch, confirm.UnmergedCommits, postLive.UnmergedCommits)
	}
	if postLive.IgnoredCount != confirm.IgnoredCount || postLive.IgnoredDigest != confirm.IgnoredDigest {
		return fmt.Errorf("%w: 工作树本地/忽略文件在确认后发生变化，请重新审阅", ai.ErrDeleteWorktreeMismatch)
	}
	return nil
}

func (a *App) confirmDeleteAgentWorktree() {
	hub := a.appHub()
	winID := a.windowID()
	latest := hub.Target(a.agents.deleteTargetID)
	if latest == nil {
		a.agents.deleteErr = a.tr("目标任务已不存在。", "Target no longer exists.")
		return
	}
	access := ai.EffectiveDeleteAccess(hub, latest, winID)
	confirm := a.agents.deleteConfirm
	confirm.DeleteBranch = a.agents.deleteBranch && latest.Availability != ai.AvailMissing && confirm.Availability != ai.AvailMissing

	// Live re-check right before deleting so any post-modal file/HEAD/branch/ignored/occupancy
	// drift aborts immediately and requires explicit re-confirmation.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 15*time.Second)
	live, inspectErr := a.inspectLiveWorktreeSnapshot(probeCtx, latest)
	probeCancel()

	if ai.IsLegacyUnstampedWorktreeTarget(latest) {
		confirm.DeleteBranch = false
		a.agents.deleteBranch = false
		if latest.Availability != ai.AvailMissing || live.Availability != ai.AvailMissing || strings.TrimSpace(live.WorktreeInstanceID) != "" {
			a.agents.deleteErr = a.tr(
				"历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑",
				"Legacy worktree target is missing its original instance ID; directory deletion is blocked until rebound.",
			)
			return
		}
	}

	if err := ai.ValidateDeleteWorktreeLive(latest, access, confirm, live); err != nil {
		synced := a.syncTargetWithLiveWorktree(latest, live)
		a.agents.deleteConfirm = ai.NewDeleteWorktreeConfirmationWithLive(synced, false, live)
		a.agents.deleteBranch = false
		msg := a.tr("工作树内容或状态在确认后已变化，请重新审阅后再确认", "Worktree content or state changed after confirmation; please review and confirm again")
		if inspectErr != nil {
			a.agents.deleteErr = msg + ": " + inspectErr.Error()
		} else {
			a.agents.deleteErr = msg + fmt.Sprintf(" (%v)", err)
		}
		return
	}

	// Atomically transition to CleanupPending via strict RunID+Version CAS BEFORE touching disk.
	prevVersion := latest.Version
	expectedRunID := latest.RunID
	pendingSpec := latest.Clone()
	epoch, err := ai.MarkCleanupPending(pendingSpec, prevVersion, expectedRunID, access)
	if err != nil {
		a.agents.deleteErr = err.Error()
		return
	}
	if err := hub.UpsertTargetCASRun(pendingSpec, expectedRunID, prevVersion); err != nil {
		a.agents.deleteErr = a.tr("目标状态已并发更新，请重试: ", "Target state changed concurrently, please retry: ") + err.Error()
		return
	}

	targetID := pendingSpec.TargetID
	finalizeHub := func(cleanErr error) error {
		cur := hub.Target(targetID)
		if cur == nil {
			return nil
		}
		curVer := cur.Version
		if cleanErr != nil {
			if err := ai.FinalizeCleanupFailed(cur, expectedRunID, epoch, cleanErr.Error()); err != nil {
				return err
			}
			return hub.UpsertTargetCASRun(cur, expectedRunID, curVer)
		}
		if err := ai.FinalizeCleanupCleaned(cur, expectedRunID, epoch); err != nil {
			return err
		}
		return hub.UpsertTargetCASRun(cur, expectedRunID, curVer)
	}

	recheckPostCAS := func(ctx context.Context, onUIThread bool) (ai.LiveWorktreeSnapshot, error) {
		postSpec := hub.Target(targetID)
		if postSpec == nil || postSpec.RunID != expectedRunID || postSpec.CleanupState != ai.CleanupPending || postSpec.CleanupEpoch != epoch {
			return ai.LiveWorktreeSnapshot{}, fmt.Errorf("%w: target state changed after CleanupPending", ai.ErrCleanupStateConflict)
		}
		postAccess := ai.EffectiveDeleteAccess(hub, postSpec, winID)
		postLive, postInspectErr := a.inspectLiveWorktreeSnapshotInMode(ctx, postSpec, onUIThread)
		if ai.IsLegacyUnstampedWorktreeTarget(postSpec) &&
			(postSpec.Availability != ai.AvailMissing || postLive.Availability != ai.AvailMissing || strings.TrimSpace(postLive.WorktreeInstanceID) != "") {
			return postLive, fmt.Errorf("%w: 历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑", ai.ErrDeleteWorktreeNotAllowed)
		}
		if err := validatePostCASDeleteSnapshot(postAccess, confirm, postLive); err != nil {
			return postLive, err
		}
		if postInspectErr != nil && postLive.Availability != ai.AvailMissing {
			return postLive, postInspectErr
		}
		return postLive, nil
	}

	// IMMEDIATELY AFTER CleanupPending CAS (and BEFORE touching disk!), re-check
	// ownership and live worktree state so any takeover or file drift during CAS
	// notification aborts cleanly via FinalizeCleanupFailed without touching disk.
	postCtx, postCancel := context.WithTimeout(context.Background(), 15*time.Second)
	postLive, postErr := recheckPostCAS(postCtx, true)
	postCancel()
	if postErr != nil {
		_ = finalizeHub(postErr)
		if latestAfter := hub.Target(targetID); latestAfter != nil {
			a.agents.deleteConfirm = ai.NewDeleteWorktreeConfirmationWithLive(latestAfter, false, postLive)
		}
		a.agents.deleteBranch = false
		a.agents.deleteErr = postErr.Error()
		return
	}

	// AvailMissing: update ONLY this target's metadata (preserving LandMerged) and
	// NEVER invoke repo-wide git worktree prune!
	if live.Availability == ai.AvailMissing {
		if err := finalizeHub(nil); err != nil {
			a.agents.deleteErr = err.Error()
			return
		}
		a.agents.deleteModalOpen = false
		a.agents.deleteErr = ""
		a.notifyToast(a.tr("已清理缺失工作树元数据", "Cleaned Missing Worktree Metadata"), pendingSpec.Title, "success")
		return
	}

	// AvailAvailable: fail-closed .git/worktree identity check + safe removal (ZERO auto-force!).
	deleteBranch := confirm.DeleteBranch
	repoRoot := pendingSpec.RepoCanonicalID
	wtDir := pendingSpec.Workdir
	expectedGitDir := pendingSpec.WorktreeGitDir
	expectedInstanceID := pendingSpec.WorktreeInstanceID
	branch := pendingSpec.Branch
	expectedDetached := pendingSpec.WorktreeDetached

	runCleanup := func(ctx context.Context, onUIThread bool) error {
		if _, err := recheckPostCAS(ctx, onUIThread); err != nil {
			return err
		}
		if strings.TrimSpace(expectedInstanceID) == "" {
			return fmt.Errorf("%w: 历史工作树目标缺少原实例标识，禁止删除目录，请先确认重绑", ai.ErrDeleteWorktreeNotAllowed)
		}
		_, _, _, locked, idErr := verifyWorktreeIdentityForDelete(ctx, repoRoot, wtDir, expectedGitDir, expectedInstanceID, branch, expectedDetached)
		if idErr != nil {
			return idErr
		}
		if locked {
			return fmt.Errorf("worktree %s is locked; unlock it before removing", wtDir)
		}
		mainRepo := git.NewRepo(repoRoot)
		if err := mainRepo.RemoveWorktree(ctx, wtDir, false); err != nil {
			return err
		}
		if deleteBranch && strings.TrimSpace(branch) != "" {
			if err := mainRepo.DeleteBranch(ctx, branch); err != nil {
				return fmt.Errorf("worktree removed, but safe branch delete failed for %q: %w", branch, err)
			}
		}
		return nil
	}

	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		cleanErr := runCleanup(ctx, true)
		cancel()
		finErr := finalizeHub(cleanErr)
		if cleanErr != nil {
			a.agents.deleteErr = cleanErr.Error()
			return
		}
		if finErr != nil {
			a.agents.deleteErr = finErr.Error()
			return
		}
		a.agents.deleteModalOpen = false
		a.agents.deleteErr = ""
		return
	}

	a.agents.deleteBusy = true
	a.agents.deleteErr = ""
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	opKey := "delete:" + targetID
	opSeq := a.registerAgentOpCancel(opKey, cancel)
	go func() {
		defer a.clearAgentOpCancel(opKey, opSeq)
		defer cancel()

		cleanErr := runCleanup(ctx, false)
		finErr := finalizeHub(cleanErr)
		a.postUI(func() {
			if a.agents.deleteTargetID != targetID {
				return
			}
			a.agents.deleteBusy = false
			if cleanErr != nil {
				a.agents.deleteErr = cleanErr.Error()
				return
			}
			if finErr != nil {
				a.agents.deleteErr = finErr.Error()
				return
			}
			a.agents.deleteModalOpen = false
			a.agents.deleteErr = ""
			a.notifyToast(a.tr("已删除工作树", "Worktree Deleted"), branch, "success")
		})
	}()
}
