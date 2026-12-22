package ui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/theme"
	"gode/internal/voice"
)

const (
	aiSidebarDefaultW float32 = 380
	aiSidebarMinW     float32 = 300
	aiSidebarMaxW     float32 = 620
	aiSmallScreenW    float32 = 1360

	// aiScrollBottomSentinel is a large finite vertical offset used to pin
	// sticky-bottom scroll containers to post-layout MaxY on the same frame.
	// Using a finite power-of-two sentinel instead of math.MaxFloat32 avoids
	// float64 cancellation in MyGo's reveal()/nearest() math (where pos-off
	// loses pos completely and snaps ScrollIntoView back to Y=0).
	aiScrollBottomSentinel float32 = 1 << 28
)

type aiStreamScroll struct {
	scroll         ui.ScrollState
	lastScrollSess string
	stickyBottom   bool
	forceBottom    bool
	anchorY        float32
	anchorHold     bool
	anchorHoldMaxY float32
}

func (s *aiStreamScroll) pinToBottom() {
	s.stickyBottom = true
	s.forceBottom = true
	s.anchorHold = false
}

func (a *App) activeAIStreamScroll() *aiStreamScroll {
	if a.ai.popover == "schedules" && a.ai.schedules.page == "transcript" {
		return &a.ai.schedules.transcriptScroll
	}
	return &a.ai.aiStreamScroll
}

// pauseAIStreamAutoScroll disengages sticky-bottom auto-scroll and restores
// scroll.Y from aiScrollBottomSentinel back to the finite pre-frame offset
// before ScrollIntoView runs during layout, so toggling an in-stream accordion
// keeps its header anchored under the pointer instead of jumping.
func (a *App) pauseAIStreamAutoScroll() {
	state := a.activeAIStreamScroll()
	state.stickyBottom = false
	state.forceBottom = false
	state.scroll.Y = state.anchorY
	state.anchorHold = true
	state.anchorHoldMaxY = state.scroll.MaxY
}

type delegateCancelEntry struct {
	sessionID string
	cancel    context.CancelFunc
}

type chatDraft struct {
	text        string
	attachments []ai.ContextAttachment
	doc         *ComposerDocument
}

// ComposerSessionKey uniquely identifies a mounted session instance (including
// manager sequence/instance, mount/delete epoch, and workspace root) so drafts
// and delayed async callbacks never silently cross session, delete, or mount
// boundaries.
type ComposerSessionKey struct {
	SessionID       string
	ManagerSeq      uint64
	ManagerInstance uint64
	SessionEpoch    uint64
	DeleteEpoch     uint64
	WorkspaceRoot   string
}

// ComposerSpanState tracks the lifecycle state of a recovered prompt segment
// inside a ComposerDocument.
type ComposerSpanState uint8

const (
	ComposerSpanIntact ComposerSpanState = iota
	ComposerSpanEdited
	ComposerSpanDeleted
	ComposerSpanAmbiguous
)

// ComposerEditReason labels why a ComposerDocument mutation occurred.
type ComposerEditReason string

const (
	ComposerEditUserInput ComposerEditReason = "user_input"
	ComposerEditFrameSync ComposerEditReason = "frame_sync"
	ComposerEditRestore   ComposerEditReason = "restore_recovered"
	ComposerEditReconcile ComposerEditReason = "reconcile"
	ComposerEditConfirm   ComposerEditReason = "confirm_reconfirm"
	ComposerEditProgram   ComposerEditReason = "programmatic"
	ComposerEditClear     ComposerEditReason = "clear"
	ComposerEditUndo      ComposerEditReason = "undo"
	ComposerEditRedo      ComposerEditReason = "redo"
)

// RecoveredComposerItem carries a single queued prompt with its own per-item
// provenance for restoration into a ComposerDocument.
type RecoveredComposerItem struct {
	Item     ai.QueuedPrompt
	Origin   unsentPromptOrigin
	TargetID string
	RunID    string
}

// ComposerSpan tracks one recovered QueuedPrompt's text provenance inside a
// ComposerDocument. Edited and Deleted spans remain as tombstones until the
// composer is cleared/sent so Undo or reappearance of OriginalText restores
// exact provenance.
type ComposerSpan struct {
	SegmentID        uint64
	QueueID          string
	SessionID        string
	TargetID         string
	RunID            string
	Origin           unsentPromptOrigin
	Item             ai.QueuedPrompt
	OriginalText     string
	Start            int
	End              int
	State            ComposerSpanState
	TextVersion      uint64
	HadAutoSep       bool // true if this span originally had an auto-inserted separator
	DriftedAmbiguous bool // true if an ambiguous span drifted on route change and blocks silent submit
	Quarantined      bool // true once already quarantined during a prior reconcile
}

// ComposerSeparator tracks an auto-inserted newline separator ("\n" or "\n\n")
// placed between recovered items or between a recovered block and user draft
// text so stripping a recovered span removes only its own auto-inserted
// separator and preserves user-typed newlines.
type ComposerSeparator struct {
	ID            uint64
	Start         int
	End           int
	Text          string
	OwnerBeforeID uint64
	OwnerAfterID  uint64
	Active        bool
}

// ReconfirmKey uniquely identifies a pending re-confirmation item and its
// corresponding composer provenance span without ever matching on text,
// trimmed text, display name, or attachment path equality. It aliases
// ai.ReconfirmOriginKey so UI composer spans and Manager PendingReconfirmRef
// entries share one immutable provenance identity.
type ReconfirmKey = ai.ReconfirmOriginKey

// ReconfirmAction selects how the user resolves one pending re-confirmation
// item by identity.
type ReconfirmAction string

const (
	ReconfirmActionFillText       ReconfirmAction = "fill_text"
	ReconfirmActionFillWithAttach ReconfirmAction = "fill_with_att"
	ReconfirmActionDiscard        ReconfirmAction = "discard"
)

func (s ComposerSpan) reconfirmKey() ReconfirmKey {
	return ReconfirmKey{
		SessionID:       strings.TrimSpace(s.SessionID),
		SessionEpoch:    s.Origin.SessionEpoch,
		HasSessionEpoch: s.Origin.HasOrigin && (s.Origin.HasSessionEpoch || s.Origin.SessionEpoch != 0),
		DeleteEpoch:     s.Origin.DelEpoch,
		HasDeleteEpoch:  s.Origin.HasOrigin && s.Origin.HasDeleteEpoch,
		QueueID:         strings.TrimSpace(s.QueueID),
		SegmentID:       s.SegmentID,
		HasSegmentID:    s.SegmentID != 0,
	}
}

// ComposerAttachmentOwner links a ComposerAttachment to one recovered span
// while remembering that span's original attachment payload, queue ID, and
// order index before any collision label rename.
type ComposerAttachmentOwner struct {
	SegmentID uint64
	QueueID   string
	OrigIndex int
	Original  ai.ContextAttachment
}

// ComposerAttachment tracks one attachment chip currently present in the
// composer with independent user vs per-recovered-item ownership.
type ComposerAttachment struct {
	InstanceID      uint64
	DisplayName     string
	Current         ai.ContextAttachment
	UserOwned       bool
	RecoveredOwners []ComposerAttachmentOwner
}

// ComposerHistorySnapshot stores a complete reversible state of a
// ComposerDocument for Undo/Redo and frame-level text restoration.
type ComposerHistorySnapshot struct {
	Revision    uint64
	Reason      ComposerEditReason
	EditStart   int
	OldEnd      int
	NewEnd      int
	BeforeSlice string
	AfterSlice  string
	Text        string
	Spans       []ComposerSpan
	Separators  []ComposerSeparator
	Attachments []ComposerAttachment
}

// ComposerSendSnapshot is the immutable, post-reconcile validated payload
// consumed once by submitAIComposer / sendRawAIPrompt.
type ComposerSendSnapshot struct {
	SessionKey   ComposerSessionKey
	Revision     uint64
	Prompt       string
	RawText      string
	Attachments  []ai.ContextAttachment
	HasAmbiguous bool
}

type composerSelectionTransition struct {
	PrevStart    int
	PrevEnd      int
	HasPrev      bool
	CurStart     int
	CurEnd       int
	HasCur       bool
	WidgetEdited bool // true ONLY when TextArea.Changed() was true on this frame
}

const composerDocMaxHistory = 64

// ComposerDocument is the single source of truth for a session's composer
// text, recovered item provenance spans, auto-inserted separators, attachment
// ownership, and reversible edit/undo history.
type ComposerDocument struct {
	SessionKey            ComposerSessionKey
	Revision              uint64
	Text                  string
	Spans                 []ComposerSpan
	Separators            []ComposerSeparator
	Attachments           []ComposerAttachment
	Undo                  []ComposerHistorySnapshot
	Redo                  []ComposerHistorySnapshot
	ResolvedReconfirmKeys map[ReconfirmKey]bool
	NextSegmentID         uint64
	NextSepID             uint64
	NextAttID             uint64
	LastSelStart          int
	LastSelEnd            int
	HasLastSel            bool
}

type aiUIState struct {
	contextLoad      *pluginContextLoad
	show             bool
	width            float32
	dragging         bool
	mgr              *ai.Manager
	mgrAtomic        atomic.Pointer[ai.Manager]
	mgrSeq           atomic.Uint64
	activeID         string
	drafts           map[string]chatDraft
	forkNext         bool
	input            string
	composer         ui.Handle
	attachments      []ai.ContextAttachment
	composerDoc      *ComposerDocument
	filePick         *attachmentPick
	fileDialog       attachmentDialog
	images           chatImageState
	terminalCommand  *chatTerminalCommand
	blockPreview     *chatBlockPreview
	commands         commandApprovalUI
	voice            *chatVoice
	voiceRunner      voice.Runner
	focusComposerEnd bool
	aiStreamScroll

	// Interactive UI toggles
	popover              string // "", "sessions", "backend", "settings", "slash", "at", "scope", "context", "mcp"
	mcp                  aiMCPPopoverState
	reviewTrayExpanded   map[string]bool
	reviewNames          map[string]string
	reviewConfirm        *workspaceReviewDecision
	progressExpanded     map[string]bool
	planExpanded         map[string]bool
	questionCustomInput  string            // deprecated legacy field kept for test compatibility
	questionDrafts       map[string]string // per-question draft replies keyed by PendingQuestion.ID
	projectRulesCache    []string
	projectRulesRoot     string
	clipboardImageReader func() ([]byte, string, error) // optional test override
	expandedActivities   map[string]bool

	// Conversation List Popover
	sessionsScope   int // 0=当前工作区, 1=全部项目
	sessionsQuery   string
	sessionsCache   []ai.SessionSummary
	sessionsWSCount int
	sessionsDirty   atomic.Bool
	sessionsScroll  ui.ScrollState
	renamingID      string
	renameRoot      string
	renameInput     string
	renameError     string
	selectTitle     bool
	deleteConfirmID string
	schedules       aiScheduleView

	// Backend & Unified Session Settings Popover
	backendScroll     ui.ScrollState
	settingsScroll    ui.ScrollState
	modelListScroll   ui.ScrollState
	customModelOpen   bool
	customModelInput  string
	fetchedModelsByID map[string][]string
	fetchingModelsFor string
	fetchModelsErr    string
	acpProbing        map[string]bool

	// Slash Command Palette & @ Context Picker
	slashCommands      []ai.SlashCommand
	slashDirty         bool
	slashRoots         string
	slashIdx           int
	slashScroll        ui.ScrollState
	lastObservedInput  string
	dismissedInlinePop string
	atQuery            string
	atFromTyping       bool
	atScroll           ui.ScrollState

	// CLI & ACP auto-discovery cache
	claudeStatus        ai.CLIStatus
	claudeChecked       bool
	claudeChecking      bool
	claudeModelsProbing bool
	acpChecked          bool
	acpChecking         bool

	// Project History Import Modal
	importOpen     bool
	importLoading  bool
	importScope    int    // 0=当前项目, 1=全部项目 (按项目分组)
	importSource   string // ""=全部, "claude", "codex"
	importQuery    string
	importItems    []ai.ExternalSession
	importScroll   ui.ScrollState
	importScanOpts *ai.ScanHistoryOptions // optional test override

	// Shared Markdown renderer options (single instance per MyGo guideline)
	mdOpts         *markdown.Options
	mdThemeSig     string
	copiedMsgKey   string
	copiedMsgUntil time.Time

	// Settings → AI & MCP editor draft state
	editingPresetIdx  int
	presetDraft       config.AIProviderPreset
	presetKeyInput    string
	presetTestRunning bool
	presetTestMsg     string
	presetTestErr     string
	ollamaModels      []string
	ollamaLoading     bool
	acpCustomOpen     bool
	acpCustomName     string
	acpCustomCmd      string
	acpCustomArgs     string
	acpCustomErr      string

	// Multi-agent delegation UI state (Plan A calm 1-line rows + dispatch modal)
	delegateModalOpen          bool
	delegateTaskInput          string
	delegateReuseChildID       string
	delegateProvider           string
	delegateBatchMode          bool
	delegateBatchProviders     map[string]bool
	delegateRepo               string
	delegateMode               string
	delegateAutoWake           bool
	delegateErr                string
	delegateExpanded           map[string]bool
	parentReturnFor            map[string]string
	delegateManuallyStopped    map[string]bool
	delegateStopEpochs         map[string]uint64
	delegateCancels            map[string]delegateCancelEntry               // protected by App.syncMu
	liveLaunching              map[string]bool                              // targetID -> protected by App.syncMu
	liveDeliveryActive         map[string]bool                              // targetID -> protected by App.syncMu
	livePendingFollowUps       map[string][]ai.QueuedPrompt                 // targetID -> protected by App.syncMu
	livePendingFollowUpTargets map[string]map[string]liveFollowUpTargetMeta // targetID -> queueID -> protected by App.syncMu
	livePendingFollowUpSeq     uint64                                       // protected by App.syncMu
	asyncSendOrigins           map[string]asyncSendOrigin                   // sessionID -> protected by App.syncMu
	asyncSendSeq               map[string]uint64                            // sessionID -> protected by App.syncMu
	turnRootSnapshots          map[string]turnRootSnapshot                  // sessionID -> protected by App.syncMu
	turnRootSnapshotSeq        uint64                                       // protected by App.syncMu
	onInspectDelegation        func(delegationID string)
	delegationHub              *ai.Hub // optional test seam; defaults to ai.GlobalHub()
}

type turnRootSnapshot struct {
	seq          uint64
	mgrSeq       uint64
	sessionEpoch uint64
	turnIter     int
	scope        ai.ScopeBinding
	visibleRoots []engine.RootIdentity
	rootsByDir   map[string]engine.RootIdentity
	rootsByID    map[string]engine.RootIdentity
}

type liveFollowUpTargetMeta struct {
	captured         bool
	sessionEpoch     uint64
	backendID        string
	backendInst      ai.Backend
	missingAtQueue   bool
	model            string
	contextEpoch     uint64
	scopeRoot        string
	followActiveFile bool
	scopeEpoch       uint64
	scope            ai.ScopeBinding
	origin           unsentPromptOrigin
}

type asyncSendOrigin struct {
	mgr         *ai.Manager
	epoch       uint64
	sendSeq     uint64
	prompt      string
	targetID    string
	runID       string
	origin      unsentPromptOrigin
	sessionKey  ComposerSessionKey
	composerRev uint64
}

func (a *App) initAI() {
	if a.ai.width < aiSidebarMinW || a.ai.width > aiSidebarMaxW {
		a.ai.width = aiSidebarDefaultW
	}
	a.ai.expandedActivities = make(map[string]bool)
	a.ai.fetchedModelsByID = make(map[string][]string)
	a.ai.acpProbing = make(map[string]bool)
	a.ai.editingPresetIdx = -1
	a.ai.sessionsDirty.Store(true)
	a.ai.slashDirty = true

	storeDir := ""
	if a.cfgPath != "" && a.cfgPath != config.DefaultPath() {
		storeDir = filepath.Join(filepath.Dir(a.cfgPath), "ai_sessions")
	}
	store := ai.NewSessionStore(storeDir)
	mySeq := a.ai.mgrSeq.Add(1)
	var mgrPtr atomic.Pointer[ai.Manager]
	var notifyPending atomic.Bool
	mgr := ai.NewManager(a.eng, store, func() {
		if a.ai.mgrSeq.Load() != mySeq {
			return
		}
		if a.windowSnapshot() == nil {
			a.ai.sessionsDirty.Store(true)
			a.publishWindowAttentionForManager(mgrPtr.Load())
			return
		}
		// Coalesce high-frequency streaming token notifications (~30fps) so each
		// individual token doesn't trigger a full-window UI rebuild.
		if notifyPending.Swap(true) {
			return
		}
		time.AfterFunc(33*time.Millisecond, func() {
			notifyPending.Store(false)
			a.postUI(func() {
				if a.ai.mgrSeq.Load() != mySeq || a.ai.mgrAtomic.Load() != mgrPtr.Load() {
					return
				}
				a.ai.sessionsDirty.Store(true)
				a.syncBackgroundGoplsHibernateForActivity()
				a.notifyScheduleApproval()
				a.notifyCommandApproval()
				a.publishWindowAttentionToHub()
			})
		})
	})
	mgrPtr.Store(mgr)
	mgr.SetBeforeTurnStartHook(func(adm ai.TurnStartAdmission) error {
		return a.canAdmitSessionTurn(mgr, adm)
	})
	mgr.SetBeforeDequeueHook(func(sessionID string) error {
		return a.canDequeueSessionFollowUp(mgr, sessionID)
	})
	mgr.SetBeforeToolWriteHook(func(sessionID, toolName string, resolvedPaths []string) error {
		return a.canToolWritePaths(mgr, sessionID, toolName, resolvedPaths)
	})
	mgr.SetOnAsyncPreBackendCancelItemsHook(func(sessionID string, items []ai.QueuedItem, cancelErr error) {
		a.handleAsyncPreBackendCancelItems(mgr, sessionID, items, cancelErr)
	})
	mgr.SetOnDeliveryOutcomeHook(func(att ai.DeliveryAttempt) {
		a.handleManagerDeliveryOutcome(mgr, att)
	})
	oldMgr := a.ai.mgrAtomic.Swap(mgr)
	a.ai.mgr = mgr
	if winID := a.windowID(); winID != "" {
		if oldMgr != nil && oldMgr != mgr {
			unregisterWindowHubMgr(winID, oldMgr)
			if hub := a.appHub(); hub != nil {
				hub.RotateWindowEpoch(winID)
				if hub != ai.GlobalHub() {
					ai.GlobalHub().RotateWindowEpoch(winID)
				}
			}
		}
		registerWindowHubMgr(winID, mgr)
	}
	a.syncAIBackends()
	a.ensureActiveAISession()
}

func (a *App) questionDraft(qID string) string {
	if a == nil || qID == "" || a.ai.questionDrafts == nil {
		return ""
	}
	return a.ai.questionDrafts[qID]
}

func (a *App) setQuestionDraft(qID, val string) {
	if a == nil || qID == "" {
		return
	}
	if val == "" {
		if a.ai.questionDrafts != nil {
			delete(a.ai.questionDrafts, qID)
		}
		return
	}
	if a.ai.questionDrafts == nil {
		a.ai.questionDrafts = make(map[string]string)
	}
	a.ai.questionDrafts[qID] = val
}

func (a *App) clearQuestionDraft(qID string) {
	if a == nil || qID == "" || a.ai.questionDrafts == nil {
		return
	}
	delete(a.ai.questionDrafts, qID)
}

func (a *App) publishWindowAttentionToHub() {
	if a == nil {
		return
	}
	mgr := a.ai.mgr
	if mgr == nil {
		mgr = a.ai.mgrAtomic.Load()
	}
	a.publishWindowAttentionForManager(mgr)
}

func attentionKindPriority(kind string) int {
	switch kind {
	case "approval":
		return 4
	case "question":
		return 3
	case "approval_snoozed":
		return 2
	case "question_snoozed":
		return 1
	default:
		return 0
	}
}

func (a *App) publishWindowAttentionForManager(mgr *ai.Manager) {
	if a == nil || a.winClosed.Load() || mgr == nil || mgr.IsClosed() {
		return
	}
	if cur := a.ai.mgrAtomic.Load(); cur != nil && cur != mgr {
		return
	}
	winID := a.windowID()
	if winID == "" {
		return
	}
	hub := a.appHub()
	epoch := hub.WindowEpoch(winID)
	att := ai.WindowAttention{
		WindowID: winID,
		Epoch:    epoch,
	}
	blocked := make(map[string]string)
	recordBlocked := func(sid, kind string) {
		sid = strings.TrimSpace(sid)
		if sid == "" {
			return
		}
		if attentionKindPriority(kind) > attentionKindPriority(blocked[sid]) {
			blocked[sid] = kind
		}
	}
	for _, ap := range mgr.AllPendingApprovals() {
		if ap.Snoozed {
			att.SnoozedApprovals++
			recordBlocked(ap.SessionID, "approval_snoozed")
		} else {
			att.PendingApprovals++
			recordBlocked(ap.SessionID, "approval")
		}
	}
	for _, q := range mgr.AllPendingQuestions() {
		if q.Snoozed {
			att.SnoozedQuestions++
			recordBlocked(q.SessionID, "question_snoozed")
		} else {
			att.PendingQuestions++
			recordBlocked(q.SessionID, "question")
		}
	}
	att.SnoozedCount = att.SnoozedApprovals + att.SnoozedQuestions
	if len(blocked) > 0 {
		att.BlockedSessions = blocked
		blockedRepos := make(map[string]string, len(blocked))
		for sid := range blocked {
			if repo := a.sessionBoundRepoCanon(mgr, hub, sid); repo != "" {
				blockedRepos[sid] = repo
			}
		}
		if len(blockedRepos) > 0 {
			att.BlockedSessionRepos = blockedRepos
		}
	}
	if a.winClosed.Load() || mgr.IsClosed() {
		return
	}
	if cur := a.ai.mgrAtomic.Load(); cur != nil && cur != mgr {
		return
	}
	hub.PublishWindowAttention(att)
}

func (a *App) syncAIBackends() {
	if a.ai.mgr == nil {
		return
	}
	if a.mcpGateway != nil {
		a.ai.mgr.SetMCPGateway(a.mcpGateway.URL(), a.mcpGateway.InternalToken())
	} else {
		a.ai.mgr.SetMCPGateway("", "")
	}
	godeExe, _ := os.Executable()
	a.ai.mgr.SyncBackends(a.cfg.AI, godeExe)
}

func (a *App) resetAIForWorkspaceSwitch() {
	a.resetAIMCPStateForWorkspaceSwitch()
	a.cancelAttachmentPick()
	a.cancelVoice()
	a.ai.images.thumbs = nil
	a.ai.images.full = nil
	a.ai.terminalCommand = nil
	a.ai.blockPreview = nil
	a.ai.commands = commandApprovalUI{}
	a.ai.reviewTrayExpanded = nil
	a.ai.reviewNames = nil
	a.ai.reviewConfirm = nil
	a.aiReviewOpen = false
	a.ai.renamingID = ""
	a.ai.focusComposerEnd = false
	a.ai.contextLoad = nil
	a.cancelAllDelegations()
	if a.ai.mgr != nil {
		if a.ai.activeID != "" {
			a.ai.mgr.Cancel(a.ai.activeID)
		}
		if winID := a.windowID(); winID != "" {
			unregisterWindowHubMgr(winID, a.ai.mgr)
			if hub := a.appHub(); hub != nil {
				hub.RotateWindowEpoch(winID)
				if hub != ai.GlobalHub() {
					ai.GlobalHub().RotateWindowEpoch(winID)
				}
			}
		}
	}
	a.clearFIMGhost()
	a.closeInlineAIEdit()
	a.ai.activeID = ""
	a.ai.drafts = nil
	a.ai.input, a.ai.lastObservedInput = "", ""
	a.ai.forkNext = false
	a.ai.attachments = nil
	a.ai.composerDoc = nil
	a.ai.popover = ""
	a.ai.progressExpanded = nil
	clear(a.ai.expandedActivities)
	a.ai.planExpanded = nil
	a.ai.questionCustomInput = ""
	a.ai.questionDrafts = nil
	a.ai.projectRulesCache = nil
	a.ai.projectRulesRoot = ""
	a.ai.schedules = aiScheduleView{}
	a.ai.importOpen = false
	a.ai.delegateModalOpen = false
	a.ai.delegateTaskInput = ""
	a.ai.delegateReuseChildID = ""
	a.ai.delegateBatchMode = false
	a.ai.delegateBatchProviders = nil
	a.ai.delegateErr = ""
	a.ai.delegateExpanded = nil
	a.ai.parentReturnFor = nil
	a.syncMu.Lock()
	a.ai.delegateManuallyStopped = nil
	a.ai.delegateStopEpochs = nil
	a.ai.liveLaunching = nil
	a.ai.liveDeliveryActive = nil
	a.ai.livePendingFollowUps = nil
	a.ai.livePendingFollowUpTargets = nil
	a.ai.asyncSendOrigins = nil
	a.ai.asyncSendSeq = nil
	a.syncMu.Unlock()
	a.ai.sessionsDirty.Store(true)
	a.ai.acpChecked = false
	a.initAI()
	a.publishWindowAttentionToHub()
}

func (a *App) probeACPCLIsAsync(force bool) {
	if a.ai.mgr == nil || a.ai.acpChecking || (a.ai.acpChecked && !force) || a.winClosed.Load() {
		return
	}
	// Avoid spawning external CLI probes during headless unit tests unless forced.
	if a.isHeadless() && !force {
		return
	}
	a.ai.acpChecking = true
	customs := append([]config.CustomACPConfig(nil), a.cfg.AI.CustomACPs...)
	disabled := make(map[string]bool, len(a.cfg.AI.DisabledCLIs))
	for k, v := range a.cfg.AI.DisabledCLIs {
		disabled[k] = v
	}
	mgr := a.ai.mgr
	run := func() []ai.DiscoveredACP {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		return ai.DiscoverACPCLIs(ctx, ai.DiscoverACPOptions{
			CustomACPs:   customs,
			DisabledCLIs: disabled,
		})
	}
	if a.isHeadless() {
		found := run()
		a.ai.acpChecked = true
		a.ai.acpChecking = false
		if a.ai.mgr == mgr {
			mgr.SetDiscoveredACP(found)
		}
		return
	}
	go func() {
		found := run()
		a.postUI(func() {
			a.ai.acpChecked = true
			a.ai.acpChecking = false
			if a.ai.mgr == mgr {
				mgr.SetDiscoveredACP(found)
				for _, item := range found {
					if item.Enabled {
						a.probeACPBackendModelsAsync(item.ID, force)
					}
				}
			}
		})
	}()
}

// probeACPBackendModelsAsync warms up an ACP CLI backend (initialize + session/new)
// in the background so its live connection status, models, reasoning efforts,
// Fast Mode support, and slash commands are ready BEFORE the first turn!
func (a *App) probeACPBackendModelsAsync(backendID string, force bool) {
	if a.ai.mgr == nil || backendID == "" || a.winClosed.Load() {
		return
	}
	b := a.ai.mgr.Backend(backendID)
	ab, ok := b.(*ai.ACPBackend)
	if !ok || ab == nil {
		return
	}
	if a.ai.acpProbing == nil {
		a.ai.acpProbing = make(map[string]bool)
	}
	if a.ai.acpProbing[backendID] {
		return
	}
	st := ab.ProbeStatus()
	if !force && (len(ab.AvailableModels()) > 0 || st.Probed) {
		return
	}
	// Keep headless UI tests fast & deterministic unless explicitly forced.
	if a.isHeadless() && !force {
		return
	}
	a.ai.acpProbing[backendID] = true
	wsRoot := ""
	if a.eng != nil {
		wsRoot = a.eng.RootDir()
	}
	mgr := a.ai.mgr
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
		defer cancel()
		_ = ab.ProbeCapabilities(ctx, wsRoot)
	}
	if a.isHeadless() {
		run()
		a.ai.acpProbing[backendID] = false
		if a.ai.mgr == mgr {
			mgr.AddCLISlashCommands(ab.CachedSlashCommands())
			a.ai.slashDirty = true
		}
		return
	}
	go func() {
		run()
		a.postUI(func() {
			a.ai.acpProbing[backendID] = false
			if a.ai.mgr == mgr {
				mgr.AddCLISlashCommands(ab.CachedSlashCommands())
				a.ai.slashDirty = true
			}
		})
	}()
}

func (a *App) openAIImportHistoryModal() {
	a.ai.popover = ""
	a.ai.importOpen = true
	a.ai.importScope = 0
	a.ai.importSource = ""
	a.ai.importQuery = ""
	a.refreshAIImportHistoryAsync()
}

func (a *App) refreshAIImportHistoryAsync() {
	if a.ai.mgr == nil || a.ai.importLoading || a.winClosed.Load() {
		return
	}
	a.ai.importLoading = true

	var roots []string
	if a.eng != nil {
		for _, r := range a.eng.WorkspaceRoots() {
			if strings.TrimSpace(r.Dir) != "" {
				roots = append(roots, r.Dir)
			}
		}
		if len(roots) == 0 && a.eng.RootDir() != "" {
			roots = []string{a.eng.RootDir()}
		}
	}
	existing := a.ai.mgr.Store().List("", "")

	var opts ai.ScanHistoryOptions
	if a.ai.importScanOpts != nil {
		opts = *a.ai.importScanOpts
		if len(opts.WorkspaceRoots) == 0 {
			opts.WorkspaceRoots = roots
		}
		if len(opts.ExistingSessions) == 0 {
			opts.ExistingSessions = existing
		}
	} else {
		opts = ai.ScanHistoryOptions{
			WorkspaceRoots:   roots,
			ExistingSessions: existing,
		}
	}

	if a.isHeadless() {
		items := ai.ScanExternalSessions(context.Background(), opts)
		a.ai.importItems = items
		a.ai.importLoading = false
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		items := ai.ScanExternalSessions(ctx, opts)
		a.postUI(func() {
			a.ai.importItems = items
			a.ai.importLoading = false
		})
	}()
}

func (a *App) targetWorkspaceForImport(ext ai.ExternalSession) string {
	if ext.MatchesCurrentProject && a.eng != nil && a.eng.RootDir() != "" {
		return a.eng.RootDir()
	}
	if ws := strings.TrimSpace(ext.WorkspaceRoot); ws != "" {
		if info, err := os.Stat(ws); err == nil && info.IsDir() {
			return filepath.Clean(ws)
		}
	}
	if a.eng != nil {
		return a.eng.RootDir()
	}
	return ext.WorkspaceRoot
}

func (a *App) importSingleExternalSession(ext ai.ExternalSession, openAfter bool) {
	if a.ai.mgr == nil {
		return
	}
	targetWS := a.targetWorkspaceForImport(ext)
	sess, existed, err := a.ai.mgr.ImportExternalSession(ext, targetWS)
	if err != nil {
		a.notifyToast(a.tr("导入历史对话失败", "History Import Failed"), err.Error(), "error")
		return
	}
	a.ai.sessionsDirty.Store(true)
	// Update cached import status immediately in modal.
	for i := range a.ai.importItems {
		if a.ai.importItems[i].Source == ext.Source && a.ai.importItems[i].ExternalID == ext.ExternalID {
			a.ai.importItems[i].AlreadyImported = true
			a.ai.importItems[i].ImportedSessionID = sess.ID
		}
	}
	if openAfter {
		a.ai.importOpen = false
		a.openSavedAISession(sess.Summary())
		if !existed {
			a.notifyToast(a.tr("已导入历史对话", "Conversation Imported"), sess.Title, "success")
		}
		return
	}
	if existed {
		a.statusMsg = a.tr("该对话已导入过，未重复创建", "Already imported")
	} else {
		a.notifyToast(a.tr("已导入历史对话", "Conversation Imported"), fmt.Sprintf("%s (%s)", sess.Title, filepath.Base(targetWS)), "success")
	}
}

func (a *App) importBatchExternalSessions(exts []ai.ExternalSession, targetWorkspace string) {
	if a.ai.mgr == nil || len(exts) == 0 {
		return
	}
	imported, skipped, last, err := a.ai.mgr.ImportExternalSessionsBatch(exts, targetWorkspace)
	a.ai.sessionsDirty.Store(true)
	a.refreshAIImportHistoryAsync()
	if err != nil && imported == 0 {
		a.notifyToast(a.tr("批量导入失败", "Batch Import Failed"), err.Error(), "error")
		return
	}
	msg := fmt.Sprintf(a.tr("新增导入 %d 条，跳过已导入 %d 条", "Imported %d, skipped %d existing"), imported, skipped)
	a.notifyToast(a.tr("历史对话批量导入完成", "History Import Complete"), msg, "success")
	if last != nil && a.eng != nil && sameWorkspaceDir(last.WorkspaceRoot, a.eng.RootDir()) {
		a.selectAIConversation(last.ID)
		a.ai.forkNext = false
		a.ai.importOpen = false
	}
}

func (a *App) probeLocalCLIsAsync(force bool) {
	a.probeClaudeCLIAsync(force)
	a.probeACPCLIsAsync(force)
}

func (a *App) probeClaudeCLIAsync(force bool) {
	if a.ai.claudeChecking || (a.ai.claudeChecked && !force) || a.winClosed.Load() {
		return
	}
	// Avoid spawning external CLI binaries during headless unit tests unless forced.
	if a.isHeadless() && !force {
		return
	}
	a.ai.claudeChecking = true
	if a.isHeadless() {
		st := ai.DetectClaudeCLI()
		a.ai.claudeStatus = st
		a.ai.claudeChecked = true
		a.ai.claudeChecking = false
		return
	}
	go func() {
		st := ai.DetectClaudeCLI()
		a.postUI(func() {
			a.ai.claudeStatus = st
			a.ai.claudeChecked = true
			a.ai.claudeChecking = false
			if st.Installed {
				a.probeClaudeModelsAsync(force)
			}
		})
	}()
}

// probeClaudeModelsAsync queries Claude Code's stream-json initialize handshake
// in the background so exact model versions (e.g. "Opus 5.5" / "claude-opus-5-5"),
// per-model effort levels, and Fast Mode support appear in the model picker!
func (a *App) probeClaudeModelsAsync(force bool) {
	if a.ai.mgr == nil || a.ai.claudeModelsProbing || a.winClosed.Load() {
		return
	}
	cb, ok := a.ai.mgr.Backend("claude_cli").(*ai.ClaudeCLIBackend)
	if !ok || cb == nil {
		return
	}
	if !force && (len(cb.AvailableModels()) > 0 || cb.Probed()) {
		return
	}
	if a.isHeadless() && !force {
		return
	}
	a.ai.claudeModelsProbing = true
	mgr := a.ai.mgr
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
		defer cancel()
		_ = cb.ProbeCapabilities(ctx)
	}
	if a.isHeadless() {
		run()
		a.ai.claudeModelsProbing = false
		if a.ai.mgr == mgr {
			mgr.AddCLISlashCommands(cb.CachedSlashCommands())
			a.ai.slashDirty = true
		}
		return
	}
	go func() {
		run()
		a.postUI(func() {
			a.ai.claudeModelsProbing = false
			if a.ai.mgr == mgr {
				mgr.AddCLISlashCommands(cb.CachedSlashCommands())
				a.ai.slashDirty = true
			}
		})
	}()
}

func (a *App) defaultAIBackendAndModel() (string, ai.BackendKind, string) {
	id := strings.TrimSpace(a.cfg.AI.DefaultBackend)
	if id == "" {
		id = "claude_cli"
	}
	if a.ai.mgr != nil {
		if b := a.ai.mgr.Backend(id); b != nil {
			return id, b.Kind(), a.defaultModelForBackend(id)
		}
		if list := a.ai.mgr.Backends(); len(list) > 0 {
			b := list[0]
			return b.ID(), b.Kind(), a.defaultModelForBackend(b.ID())
		}
	}
	return "claude_cli", ai.BackendClaudeCLI, a.defaultModelForBackend("claude_cli")
}

func (a *App) defaultModelForBackend(backendID string) string {
	for _, pr := range a.cfg.AI.Presets {
		if pr.ID == backendID {
			return strings.TrimSpace(pr.Model)
		}
	}
	if a.cfg.AI.BackendModels != nil {
		return strings.TrimSpace(a.cfg.AI.BackendModels[backendID])
	}
	return ""
}

func (a *App) defaultAIApproval() ai.ApprovalPolicy {
	switch strings.ToLower(strings.TrimSpace(a.cfg.AI.DefaultApproval)) {
	case "auto":
		return ai.ApprovalAuto
	case "bypass", "bypasspermissions":
		return ai.ApprovalBypass
	case "dontask", "readonly":
		return ai.ApprovalReadOnly
	default:
		return ai.ApprovalReview
	}
}

func (a *App) effectiveSessionApproval(sess ai.Session) ai.ApprovalPolicy {
	if sess.Approval != "" {
		return sess.Approval
	}
	return a.defaultAIApproval()
}

func (a *App) setDefaultAIApproval(raw string) {
	a.cfg.AI.DefaultApproval = raw
	a.cfg.AI.DefaultApproval = a.cfg.AI.EffectiveApproval()
	a.persistSettings()
	if a.ai.mgr == nil || a.ai.activeID == "" {
		return
	}
	snap, running, _, ok := a.ai.mgr.SnapshotSession(a.ai.activeID)
	if !ok || running || len(snap.Messages) > 0 || a.ai.mgr.IsRunningTask(snap.ID) || a.isSessionContractReadOnly(snap) {
		return
	}
	pol := a.defaultAIApproval()
	if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) {
		if len(s.Messages) == 0 {
			s.Approval = pol
		}
	}); err != nil {
		a.notifySessionUpdateError(err)
	}
}

func (a *App) ensureActiveAISession() *ai.Session {
	if a.ai.mgr == nil || a.eng == nil {
		return nil
	}
	wsRoot := a.eng.RootDir()
	if a.ai.activeID != "" && !a.ai.mgr.IsRunningTask(a.ai.activeID) {
		if rt := a.ai.mgr.GetRuntime(wsRoot, a.ai.activeID); rt != nil && rt.Session != nil {
			return rt.Session
		}
	}
	// Try loading the most recent persisted session for this workspace.
	for _, item := range a.ai.mgr.Store().List(wsRoot, "") {
		if a.ai.mgr.IsRunningTask(item.ID) {
			continue
		}
		if rt := a.ai.mgr.GetRuntime(wsRoot, item.ID); rt != nil && rt.Session != nil {
			a.selectAIConversation(item.ID)
			return rt.Session
		}
	}
	return a.newAIDraftSession()
}

// Keep pending text and attachments scoped to one conversation in this
// workspace. Switching back restores the draft without writing it to disk.
func (a *App) selectAIConversation(id string) {
	old := a.ai.activeID
	if old == id {
		return
	}
	a.ai.blockPreview = nil
	a.ai.commands.dialog = nil
	a.cancelAttachmentPick()
	a.cancelVoice()
	a.ai.images.full = nil
	a.ai.contextLoad = nil
	a.ai.focusComposerEnd = false
	a.ai.progressExpanded = nil
	clear(a.ai.expandedActivities)
	a.ai.planExpanded = nil
	if old != "" && id != "" {
		hasDocState := a.ai.composerDoc != nil && a.ai.composerDoc.SessionKey.SessionID == strings.TrimSpace(old) &&
			(len(a.ai.composerDoc.Spans) > 0 || len(a.ai.composerDoc.Undo) > 0 || len(a.ai.composerDoc.Redo) > 0 || len(a.ai.composerDoc.Attachments) > 0 || a.ai.composerDoc.Text != "")
		if a.ai.input != "" || len(a.ai.attachments) > 0 || hasDocState {
			doc := a.syncComposerDocFromFields(old, nil)
			if a.ai.drafts == nil {
				a.ai.drafts = make(map[string]chatDraft)
			}
			savedDoc := doc.Clone()
			a.ai.drafts[old] = chatDraft{
				text:        savedDoc.Text,
				attachments: savedDoc.LiveAttachments(),
				doc:         savedDoc,
			}
		}
	}
	draft := a.ai.drafts[id]
	delete(a.ai.drafts, id)
	a.ai.activeID = id
	curKey := a.currentComposerSessionKey(id)
	if draft.doc != nil && composerDraftMatchesSessionKey(draft.doc.SessionKey, curKey) {
		restored := draft.doc.Clone()
		a.ai.composerDoc = restored
		a.syncFieldsFromComposerDoc(restored)
	} else {
		fresh := NewComposerDocument(curKey)
		// Only adopt legacy doc-less text/attachments when not explicitly
		// rejected by a mismatched draft.doc (e.g. deleted+recreated session,
		// manager swap, or different workspace root).
		if draft.doc == nil {
			if draft.text != "" {
				fresh.Text = draft.text
			}
			if len(draft.attachments) > 0 {
				fresh.SyncAttachmentsFromSlice(draft.attachments)
			}
		}
		a.ai.composerDoc = fresh
		a.syncFieldsFromComposerDoc(fresh)
	}
	if id != "" {
		a.reconcileRecoveredComposerForSession(id)
	}
}

func (a *App) newAIDraftSession() *ai.Session {
	if a.ai.mgr == nil || a.eng == nil {
		return nil
	}
	bID, bKind, model := a.defaultAIBackendAndModel()
	mode := ai.AgentMode(a.cfg.AI.EffectiveMode())
	approval := a.defaultAIApproval()
	scope := ""
	follow := false
	effort, tier := "", ""
	if cur := a.currentAISessionSnapshot(); cur != nil {
		if cur.BackendID != "" {
			bID = cur.BackendID
			bKind = cur.BackendKind
		}
		if cur.Model != "" {
			model = cur.Model
		}
		if cur.Mode != "" {
			mode = cur.Mode
		}
		scope = cur.ScopeRoot
		follow = cur.FollowActiveFile
		effort, tier = cur.Effort, cur.ServiceTier
	}
	s := ai.NewDraftSession(a.eng.RootDir(), bID, bKind, model, mode, approval)
	s.ScopeRoot = scope
	s.FollowActiveFile = follow
	s.Effort, s.ServiceTier = effort, tier
	a.ai.mgr.PutSession(s)
	a.selectAIConversation(s.ID)
	a.ai.forkNext = false
	a.ai.popover = ""
	a.ai.renamingID = ""
	a.ai.deleteConfirmID = ""
	return s
}

func (a *App) currentAISessionSnapshot() *ai.Session {
	if a.ai.mgr == nil || a.ai.activeID == "" {
		return nil
	}
	snap, _, _, ok := a.ai.mgr.SnapshotSession(a.ai.activeID)
	if !ok {
		return nil
	}
	return &snap
}

func (a *App) toggleAISidebar(c *ui.Context) {
	a.lastScrolledTabKey = ""
	if a.ai.show {
		a.cancelAttachmentPick()
		a.cancelVoice()
		a.ai.show = false
		a.ai.popover = ""
		return
	}
	a.openAISidebar(c)
}

func (a *App) openAISidebar(c *ui.Context) {
	a.lastScrolledTabKey = ""
	a.ai.show = true
	a.ensureActiveAISession()
	a.probeLocalCLIsAsync(false)
	// Reviewer #13: On narrow screens (< 1360px), auto-collapse left file tree so
	// the code editor stays spacious when AI sidebar opens.
	autoCollapse := a.cfg.AI.AutoCollapseTreeOnSmall == nil || *a.cfg.AI.AutoCollapseTreeOnSmall
	if autoCollapse && a.showSidebar && c != nil {
		if w := a.rootHandle.Bounds(c).W; w > 0 && w < aiSmallScreenW {
			a.showSidebar = false
		}
	}
	if c != nil {
		a.ai.composer.Focus(c)
	}
}

// openAIWithPrompt opens the right AI Agent Island, optionally attaches context
// chips, populates or sends prompt immediately. Used by Gode-native AI entries:
// ⇧⌘L selection, Tests panel "AI 修复", gopls Quick Fix "AI 修复", etc.
func (a *App) openAIWithPrompt(prompt string, attachments []ai.ContextAttachment, autoSend bool) {
	a.ai.show = true
	a.ai.popover = ""
	sess := a.ensureActiveAISession()
	a.probeLocalCLIsAsync(false)
	for _, att := range attachments {
		a.addAIAttachment(att)
	}
	if autoSend && sess != nil && strings.TrimSpace(prompt) != "" {
		a.setComposerTextProgrammatic(prompt, ComposerEditProgram)
		a.submitAIComposer()
		return
	}
	if strings.TrimSpace(prompt) != "" {
		a.appendComposerTextProgrammatic(prompt, "\n", ComposerEditProgram)
	}
}

func (a *App) addAIAttachment(att ai.ContextAttachment) {
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc != nil {
		if invKey := doc.AddUserAttachment(att); invKey != "" {
			delete(a.ai.images.thumbs, invKey)
		}
		a.syncFieldsFromComposerDoc(doc)
		return
	}
	for i, existing := range a.ai.attachments {
		if (att.Kind == "file" || att.Kind == "dir") && existing.Kind == att.Kind && att.Path != "" && existing.Path != "" {
			if filepath.Clean(att.Path) == filepath.Clean(existing.Path) {
				a.ai.attachments[i] = att
				return
			}
			continue
		}
		if att.Kind == "image" && existing.Kind == "image" {
			if chatImageKey(existing) != chatImageKey(att) {
				continue
			}
			delete(a.ai.images.thumbs, chatImageKey(att))
			a.ai.attachments[i] = att
			return
		}
		if existing.Kind == att.Kind && existing.Label == att.Label {
			a.ai.attachments[i] = att
			return
		}
	}
	a.ai.attachments = append(a.ai.attachments, att)
}

func (a *App) hasAIAttachmentKind(kind string) bool {
	for _, att := range a.ai.attachments {
		if att.Kind == kind {
			return true
		}
	}
	return false
}

// sendSelectionToAI grabs the active editor selection (or current line) and attaches
// it as a crisp chip in the AI sidebar composer (⇧⌘L or editor context menu).
func (a *App) sendSelectionToAI(c *ui.Context) {
	tab := a.currentTab()
	a.openAISidebar(c)
	if tab == nil || tab.doc == nil {
		return
	}
	sel := tab.editor.Selection()
	buf := tab.doc.Buffer
	var snippet string
	var startLine, endLine int
	if !sel.Empty() {
		snippet = buf.Slice(sel.Start(), sel.End())
		startLine = buf.Pos(sel.Start()).Line + 1
		endLine = buf.Pos(sel.End()).Line + 1
	} else {
		cur := tab.editor.CursorPos()
		startLine = cur.Line + 1
		endLine = startLine
		snippet = buf.Line(cur.Line)
	}
	if len(snippet) > 12_000 {
		snippet = snippet[:12_000] + "\n... [truncated]"
	}
	rel := tab.doc.RelPath
	label := fmt.Sprintf("%s:L%d", rel, startLine)
	if endLine > startLine {
		label = fmt.Sprintf("%s:L%d-L%d", rel, startLine, endLine)
	}
	a.addAIAttachment(ai.ContextAttachment{
		Kind:      "selection",
		Label:     label,
		Path:      rel,
		StartLine: startLine,
		EndLine:   endLine,
		Content:   snippet,
	})
}

func (a *App) buildDebugContextAttachment() *ai.ContextAttachment {
	if a.eng == nil {
		return nil
	}
	dbg, err := a.eng.DebugState(context.Background())
	if err != nil || dbg == nil || dbg.State != "paused" {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Debugger paused at %s:%d (reason: %s)\n", dbg.CurrentPath, dbg.CurrentLine, dbg.StopReason)
	if len(dbg.Stack) > 0 {
		sb.WriteString("Call Stack:\n")
		for i, fr := range dbg.Stack {
			if i >= 8 {
				break
			}
			fmt.Fprintf(&sb, "  #%d %s (%s:%d)\n", i, fr.Name, fr.Path, fr.Line)
		}
	}
	if len(dbg.Variables) > 0 {
		sb.WriteString("Locals:\n")
		for i, v := range dbg.Variables {
			if i >= 20 {
				break
			}
			fmt.Fprintf(&sb, "  %s (%s) = %s\n", v.Name, v.Type, v.Value)
		}
	}
	shortFile := filepath.Base(dbg.CurrentPath)
	if rel := a.eng.VirtualRelPath(dbg.CurrentPath); rel != "" && !strings.HasPrefix(rel, "..") {
		shortFile = rel
	}
	return &ai.ContextAttachment{
		Kind:      "debug_state",
		Label:     fmt.Sprintf("调试 %s:%d", shortFile, dbg.CurrentLine),
		Path:      shortFile,
		StartLine: dbg.CurrentLine,
		Content:   sb.String(),
	}
}

func (a *App) buildDiagnosticsAttachment() *ai.ContextAttachment {
	if a.eng == nil {
		return nil
	}
	diags, err := a.eng.Diagnostics(context.Background(), "")
	if err != nil || len(diags) == 0 {
		return nil
	}
	var sb strings.Builder
	for i, d := range diags {
		if i >= 30 {
			fmt.Fprintf(&sb, "... +%d more diagnostics\n", len(diags)-i)
			break
		}
		fmt.Fprintf(&sb, "%s:%d:%d [%s] %s\n", d.RelPath, d.Line, d.Col, d.Severity, d.Message)
	}
	return &ai.ContextAttachment{
		Kind:    "diagnostics",
		Label:   fmt.Sprintf("诊断 (%d)", len(diags)),
		Content: sb.String(),
	}
}

func (a *App) buildFailingTestsAttachment() *ai.ContextAttachment {
	if a.eng == nil {
		return nil
	}
	rep := a.eng.LastTestReport()
	if rep == nil || rep.Failed == 0 {
		return nil
	}
	var sb strings.Builder
	count := 0
	for _, tc := range rep.Cases {
		if tc.Status != "fail" {
			continue
		}
		count++
		fmt.Fprintf(&sb, "FAIL %s :: %s\n%s\n", tc.Package, tc.Name, strings.TrimSpace(tc.Output))
		if sb.Len() > 10_000 {
			sb.WriteString("... [truncated]\n")
			break
		}
	}
	if count == 0 {
		return nil
	}
	return &ai.ContextAttachment{
		Kind:    "test_failure",
		Label:   fmt.Sprintf("失败测试 (%d)", count),
		Content: sb.String(),
	}
}

func (a *App) buildGitDiffAttachment() *ai.ContextAttachment {
	if a.eng == nil {
		return nil
	}
	st, err := a.eng.GitStatus(context.Background(), "")
	if err != nil || st == nil || !st.IsRepo {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Branch: %s\n", st.Branch)
	for _, f := range st.Staged {
		fmt.Fprintf(&sb, "Staged: %s %s\n", f.Code, f.RelPath)
	}
	for _, f := range st.Unstaged {
		fmt.Fprintf(&sb, "Modified: %s %s\n", f.Code, f.RelPath)
	}
	for _, f := range st.Conflicts {
		fmt.Fprintf(&sb, "Conflict: %s %s\n", f.Code, f.RelPath)
	}
	if sb.Len() < 24 {
		return nil
	}
	return &ai.ContextAttachment{
		Kind:    "git_diff",
		Label:   "Git 变更状态",
		Content: sb.String(),
	}
}

func (a *App) aiContextRoots(scope string) []string {
	if a.eng == nil {
		return nil
	}
	return ai.ContextRoots(a.eng.WorkspaceRoots(), a.eng.RootDir(), scope)
}

func (a *App) projectRuleFiles(scope string) []string {
	rootDirs := a.aiContextRoots(scope)
	key := strings.Join(rootDirs, "\x00")
	if key == "" {
		return nil
	}
	if a.ai.projectRulesRoot == key {
		return a.ai.projectRulesCache
	}
	names := ai.ChatRuleFiles(rootDirs)
	a.ai.projectRulesRoot = key
	a.ai.projectRulesCache = names
	return names
}

func (a *App) aiFollowUpSuggestions(sess ai.Session, reviews []engine.AgentFileReview) ([]ai.FollowUpSuggestion, bool) {
	if a.ai.mgr == nil {
		return nil, false
	}
	model, pending := a.ai.mgr.ModelFollowUps(sess.ID)
	ide := ai.IDEContextState{
		ModelSuggestions: model,
		English:          a.cfg.Locale == "en",
		ReviewFileCount:  len(reviews),
		HasGitChanges:    len(a.gitStatus.Staged)+len(a.gitStatus.Unstaged)+len(a.gitStatus.Conflicts) > 0,
	}
	if tab := a.currentTab(); tab != nil && tab.doc != nil {
		ide.ActiveFile = tab.doc.RelPath
	}
	if a.eng != nil {
		if rep := a.eng.LastTestReport(); rep != nil && rep.Failed > 0 {
			ide.FailedTests = rep.Failed
		}
		if diags, err := a.eng.Diagnostics(context.Background(), ""); err == nil {
			for _, d := range diags {
				if strings.EqualFold(d.Severity, "error") || d.Severity == "1" {
					ide.ErrorDiagnostics++
				}
			}
		}
		if dbg, err := a.eng.DebugState(context.Background()); err == nil && dbg != nil && dbg.State == "paused" {
			ide.DebugPaused = true
		}
	}
	return ai.BuildFollowUpSuggestions(sess, a.ai.mgr.SuggestedPrompt(sess.ID), ide), pending
}

func (a *App) acceptAIFollowUp(sess ai.Session, s ai.FollowUpSuggestion, sendNow bool) {
	if a.ai.mgr == nil || strings.TrimSpace(s.Prompt) == "" {
		return
	}
	if s.SwitchToAgent && sess.Mode == ai.ModePlan {
		if a.isSessionContractReadOnly(sess) {
			a.refuseReadOnlyModeEscalation()
			return
		}
		if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(st *ai.Session) {
			st.Mode = ai.ModeAgent
		}); err != nil {
			a.notifySessionUpdateError(err)
			return
		}
	}
	if sendNow {
		if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
			a.sendRawAIPrompt(rt.Session, s.Prompt)
		}
		return
	}
	a.setComposerTextProgrammatic(s.Prompt, ComposerEditProgram)
	a.ai.focusComposerEnd = true
	a.ai.popover = ""
	a.statusMsg = a.tr("已填入下一句建议（按 Enter 发送）", "Filled suggested prompt (Enter to send)")
}

func (a *App) pasteAIImageFromClipboard() bool {
	var (
		data []byte
		name string
		err  error
	)
	if a.ai.clipboardImageReader != nil {
		data, name, err = a.ai.clipboardImageReader()
	} else {
		if a.windowSnapshot() == nil {
			return false
		}
		data, name, err = ai.ReadClipboardImage()
	}
	if err != nil || len(data) == 0 {
		return false
	}
	// ReadClipboardImage returns a MIME type (e.g. "image/png") as its 2nd value;
	// pass empty preferredName so SaveImageAttachment generates "截图 N (PNG · ...)".
	if strings.HasPrefix(name, "image/") {
		name = ""
	}
	return a.attachAIImage(data, name)
}

func (a *App) attachAIImage(data []byte, name string) bool {
	att, err := ai.SaveImageAttachment(data, name)
	if err != nil {
		a.notifyToast(a.tr("无法附加图片", "Image Attach Failed"), err.Error(), "error")
		return false
	}
	a.addAIAttachment(att)
	a.statusMsg = fmt.Sprintf(a.tr("已附加截图：%s", "Attached image: %s"), att.Label)
	return true
}

func (a *App) attachAIImageFile(path string) bool {
	att, err := ai.NewImageAttachmentFromFile(path)
	if err != nil {
		a.notifyToast(a.tr("无法附加图片", "Image Attach Failed"), err.Error(), "error")
		return false
	}
	a.addAIAttachment(att)
	a.statusMsg = fmt.Sprintf(a.tr("已附加图片：%s", "Attached image: %s"), att.Label)
	return true
}

func (a *App) submitAIComposer() {
	if a.ai.contextLoad != nil || a.ai.voice != nil || a.ai.filePick != nil {
		return
	}
	if a.ai.mgr == nil {
		return
	}
	if sid := strings.TrimSpace(a.ai.activeID); sid != "" {
		a.reconcileRecoveredComposerForSession(sid)
	}
	sess := a.ensureActiveAISession()
	if sess == nil {
		return
	}
	// Re-reconcile in case ensureActiveAISession created/selected a session,
	// then refresh the document's post-reconcile SessionKey and take one
	// immutable validated snapshot.
	a.reconcileRecoveredComposerForSession(sess.ID)
	doc := a.syncComposerDocFromFields(sess.ID, nil)
	if doc != nil {
		doc.SessionKey = a.currentComposerSessionKey(sess.ID)
	}
	snapDoc := doc.SendSnapshot()
	if snapDoc.HasAmbiguous {
		msg := a.tr("输入框中存在与待确认旧指令同文的歧义内容，请先确认或丢弃待确认项后再发送（已保留草稿）", "Composer contains text ambiguous with a pending re-confirmation item; confirm or discard the pending item before sending (draft preserved).")
		a.statusMsg = msg
		a.notifyToast(a.tr("需要确认草稿来源", "Confirm Draft Provenance"), msg, "warning")
		return
	}
	prompt := snapDoc.Prompt
	if prompt == "" {
		if len(snapDoc.Attachments) == 0 {
			return
		}
		hasImg := false
		for _, att := range snapDoc.Attachments {
			if att.Kind == "image" {
				hasImg = true
				break
			}
		}
		if hasImg {
			prompt = a.tr("请分析附带的图片内容并给出建议。", "Please analyze the attached image(s) and help me with it.")
		} else {
			prompt = a.tr("请分析附带的上下文内容并给出建议。", "Please analyze the attached context and help me with it.")
		}
		snapDoc.Prompt = prompt
	}
	// Handle `/` slash commands first!
	if cmdName, args, isSlash := ai.ParseSlashInput(prompt); isSlash && cmdName != "" {
		if a.tryHandleSlashSubmit(sess, cmdName, args) {
			return
		}
	}
	a.sendRawAIPromptFromSnapshot(sess, prompt, &snapDoc)
}

type aiSessionSendGuard struct {
	blocked           bool
	readOnlyStrip     string
	canRebindWorktree bool
	rebindSummary     string
	rebindGitDir      string
	rebindBranch      string
	rebindHasBranch   bool
	rebindInstanceID  string
	toastTitle        string
	toastMsg          string
	toastTone         string
	targetSpec        *ai.TargetSpec
	effectiveRepo     string
	effectiveDir      string
}

func readWorktreeHeadFast(dir string) (branch, instanceID string) {
	_, branch, instanceID, _ = readWorktreeIdentityPreview(dir)
	return branch, instanceID
}

func (a *App) buildWorktreeRebindSummary(snap ai.Session, spec *ai.TargetSpec, checkDir string) string {
	summary, _, _, _, _ := a.buildWorktreeRebindInfo(snap, spec, checkDir)
	return summary
}

func isEmptyWorkspacePath(p string) bool {
	if p == "" {
		return true
	}
	if strings.TrimSpace(p) == "" {
		_, err := os.Lstat(p)
		return err != nil
	}
	return false
}

func rawWorkspacePath(p string) string {
	if isEmptyWorkspacePath(p) {
		return ""
	}
	return p
}

func containsRawDotDot(p string) bool {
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

func makeAbsRawWorkspacePath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if runtime.GOOS == "windows" {
		if vol := filepath.VolumeName(p); vol != "" {
			if volBase, err := filepath.Abs(vol + "."); err == nil && volBase != "" {
				rest := p[len(vol):]
				if strings.HasSuffix(volBase, string(filepath.Separator)) {
					return volBase + rest
				}
				return volBase + string(filepath.Separator) + rest
			}
			return p
		}
		if os.IsPathSeparator(p[0]) {
			if wd, err := os.Getwd(); err == nil && wd != "" {
				if vol := filepath.VolumeName(wd); vol != "" {
					return vol + p
				}
			}
			return p
		}
	}
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return p
	}
	if strings.HasSuffix(wd, string(filepath.Separator)) {
		return wd + p
	}
	return wd + string(filepath.Separator) + p
}

func splitRawWorkspacePathLast(p string) (parent, base string, ok bool) {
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

// canonicalRawWorkspaceKey resolves symlinks BEFORE applying any lexical ".."
// cleanup and preserves legitimate leading/trailing whitespace in path names.
func canonicalRawWorkspaceKey(p string) string {
	if isEmptyWorkspacePath(p) {
		return ""
	}
	raw := makeAbsRawWorkspacePath(p)
	if resolved, err := filepath.EvalSymlinks(raw); err == nil && !isEmptyWorkspacePath(resolved) {
		return filepath.Clean(resolved)
	}
	cur := raw
	var tail []string
	for {
		parent, base, ok := splitRawWorkspacePathLast(cur)
		if !ok {
			if containsRawDotDot(raw) {
				return raw
			}
			return filepath.Clean(raw)
		}
		tail = append(tail, base)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && !isEmptyWorkspacePath(resolved) {
			if len(tail) > 0 {
				if info, stErr := os.Stat(resolved); stErr == nil && !info.IsDir() {
					return raw
				}
				if tail[len(tail)-1] == ".." {
					return raw
				}
			}
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func safeCleanWorkspacePath(p string) string {
	if isEmptyWorkspacePath(p) {
		return ""
	}
	cleaned := filepath.Clean(p)
	if !containsRawDotDot(p) {
		return cleaned
	}
	if sameRawWorkspaceDir(p, cleaned) {
		return cleaned
	}
	if canon := canonicalRawWorkspaceKey(p); canon != "" {
		return canon
	}
	return cleaned
}

func sameRawWorkspaceDir(a, b string) bool {
	if isEmptyWorkspacePath(a) || isEmptyWorkspacePath(b) {
		return false
	}
	if a == b {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA == nil && errB == nil {
		if ia.IsDir() && ib.IsDir() {
			return os.SameFile(ia, ib)
		}
		if ia.IsDir() != ib.IsDir() {
			return false
		}
		return os.SameFile(ia, ib)
	}
	if (errA == nil && (errors.Is(errB, os.ErrNotExist) || errors.Is(errB, syscall.ENOTDIR))) ||
		(errB == nil && (errors.Is(errA, os.ErrNotExist) || errors.Is(errA, syscall.ENOTDIR))) {
		return false
	}
	ca := canonicalRawWorkspaceKey(a)
	cb := canonicalRawWorkspaceKey(b)
	if ca == "" || cb == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func isPathWithinWorkspaceDir(path, dir string) bool {
	cp := canonicalRawWorkspaceKey(path)
	cd := canonicalRawWorkspaceKey(dir)
	if cp == "" || cd == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		cp = strings.ToLower(cp)
		cd = strings.ToLower(cd)
	}
	if cp == cd {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(cd, sep) {
		return strings.HasPrefix(cp, cd)
	}
	return strings.HasPrefix(cp, cd+sep)
}

func hubAccessRootKey(dir string) string {
	if canon := canonicalRawWorkspaceKey(dir); canon != "" {
		return canon
	}
	return rawWorkspacePath(dir)
}

func resolveScopeRootDir(eng *engine.Engine, scopeRoot string) string {
	raw := rawWorkspacePath(scopeRoot)
	if raw == "" {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if eng != nil {
		for _, r := range eng.WorkspaceRoots() {
			if r.Name == raw || (trimmed != "" && r.Name == trimmed) || sameRawWorkspaceDir(r.Dir, raw) {
				return rawWorkspacePath(r.Dir)
			}
		}
		if rootDir := rawWorkspacePath(eng.RootDir()); rootDir != "" && sameRawWorkspaceDir(rootDir, raw) {
			return rootDir
		}
	}
	if filepath.IsAbs(raw) {
		return raw
	}
	return ""
}

func (a *App) buildWorktreeRebindInfo(snap ai.Session, spec *ai.TargetSpec, checkDir string) (summary, currentGitDir, currentBranch, currentInstanceID string, hasBranch bool) {
	expDir := rawWorkspacePath(snap.BoundWorkdir)
	if expDir == "" && spec != nil {
		expDir = rawWorkspacePath(spec.Workdir)
	}
	if expDir == "" {
		expDir = rawWorkspacePath(snap.WorkspaceRoot)
	}
	expBranch := strings.TrimSpace(snap.BoundWorktreeBranch)
	if expBranch == "" && spec != nil {
		expBranch = strings.TrimSpace(spec.Branch)
	}
	expInst := strings.TrimSpace(snap.BoundWorktreeInstanceID)
	if expInst == "" && spec != nil {
		expInst = strings.TrimSpace(spec.WorktreeInstanceID)
	}
	curDir := rawWorkspacePath(checkDir)
	if curDir == "" {
		if curEng := a.activeEngine(); curEng != nil {
			curDir = rawWorkspacePath(curEng.RootDir())
		}
	}
	curGitDir, curBranch, curInst, curHasBranch := readWorktreeIdentityPreview(curDir)

	var expParts []string
	if expDir != "" {
		expParts = append(expParts, expDir)
	}
	if expBranch != "" {
		expParts = append(expParts, a.tr("分支 ", "branch ")+expBranch)
	} else if snap.BoundWorktreeDetached || (spec != nil && spec.WorktreeDetached) {
		expParts = append(expParts, a.tr("分离 HEAD", "detached HEAD"))
	}
	if expInst != "" {
		expParts = append(expParts, "id="+expInst)
	} else {
		expParts = append(expParts, a.tr("无实例标识", "no instance ID"))
	}

	var curParts []string
	if curDir != "" {
		curParts = append(curParts, curDir)
	}
	if curBranch != "" {
		curParts = append(curParts, a.tr("分支 ", "branch ")+curBranch)
	} else if curHasBranch {
		curParts = append(curParts, a.tr("分离 HEAD", "detached HEAD"))
	}
	if curInst != "" {
		curParts = append(curParts, "id="+curInst)
	} else {
		curParts = append(curParts, a.tr("无实例标识", "no instance ID"))
	}

	return fmt.Sprintf(a.tr("原绑定: %s · 当前目录: %s", "Expected: %s · Current: %s"),
		strings.Join(expParts, " / "), strings.Join(curParts, " / ")), curGitDir, curBranch, curInst, curHasBranch
}

func (a *App) workspaceHasRoot(dir string) bool {
	if a == nil || a.eng == nil || isEmptyWorkspacePath(dir) {
		return false
	}
	if sameRawWorkspaceDir(dir, a.eng.RootDir()) {
		return true
	}
	for _, r := range a.eng.WorkspaceRoots() {
		if sameRawWorkspaceDir(dir, r.Dir) {
			return true
		}
	}
	return false
}

func (a *App) linkedTargetForSession(snap ai.Session) *ai.TargetSpec {
	if a == nil {
		return nil
	}
	return a.linkedTargetForSessionInHub(a.appHub(), snap)
}

func (a *App) linkedTargetForSessionInHub(hub *ai.Hub, snap ai.Session) *ai.TargetSpec {
	if hub == nil {
		return nil
	}
	if tid := strings.TrimSpace(snap.TargetID); tid != "" {
		return hub.Target(tid)
	}
	if strings.TrimSpace(snap.ID) == "" {
		return nil
	}
	var best *ai.TargetSpec
	for _, spec := range hub.Targets() {
		if spec == nil || spec.SessionID != snap.ID {
			continue
		}
		if best == nil {
			best = spec
			continue
		}
		// Prefer non-cleaned over cleaned; otherwise latest UpdatedAt/Version.
		if best.CleanupState == ai.CleanupCleaned && spec.CleanupState != ai.CleanupCleaned {
			best = spec
			continue
		}
		if spec.CleanupState == ai.CleanupCleaned && best.CleanupState != ai.CleanupCleaned {
			continue
		}
		if spec.UpdatedAt.After(best.UpdatedAt) || (spec.UpdatedAt.Equal(best.UpdatedAt) && spec.Version > best.Version) {
			best = spec
		}
	}
	return best
}

type preBackendRejectError struct {
	reason string
}

func (e *preBackendRejectError) Error() string {
	if e == nil {
		return ""
	}
	return e.reason
}

func newPreBackendRejectError(reason string) error {
	return &preBackendRejectError{reason: reason}
}

func isPreBackendRejectError(err error) (string, bool) {
	var re *preBackendRejectError
	if errors.As(err, &re) && re != nil {
		return re.reason, true
	}
	return "", false
}

func isWorktreeIdentityReason(reason string) bool {
	switch reason {
	case "pending_rebind_tx",
		"rebind_in_progress",
		"legacy_unstamped_worktree",
		"workdir_mismatch",
		"worktree_instance_mismatch",
		"worktree_gitdir_mismatch",
		"worktree_branch_mismatch",
		"worktree_detached_mismatch",
		"worktree_identity_mismatch",
		"worktree_binding_unsynced",
		"repo_mismatch",
		"live_physical_dir_drift":
		return true
	default:
		return false
	}
}

func (a *App) launchIneligibleMessage(reason string) string {
	switch reason {
	case "window_ownership_lost":
		return a.tr("当前仓库已由其他窗口接管，不可启动目标任务", "Repository is managed by another window; cannot launch target task.")
	case "scope_root_mismatch":
		return a.tr("当前 AI 范围超出已绑定任务的仓库根目录，请切回绑定仓库或为该仓库新建任务", "Selected AI scope is outside the bound task's repository root; switch back to the bound repo or start a new task for that repo.")
	case "session_scope_follow_active_file_drift":
		return a.tr("会话作用域的「跟随当前文件」设置已变更，已阻止旧写入请求执行", "Session follow-active-file scope changed; blocked stale write request.")
	case "live_physical_dir_drift":
		return a.tr("Live 目标物理目录身份已变更（目录被替换或软链接已改指），已中止执行", "Live target physical directory identity changed (directory replaced or symlink retargeted); execution aborted.")
	case "target_read_only":
		return a.tr("只读目标不可写入，请新建可写任务", "Read-only target cannot accept writable turns; start a new writable task.")
	case "session_readonly_drift":
		return a.tr("会话已切换为只读模式，已阻止写入请求执行", "Session switched to read-only mode; blocked writable turn execution.")
	case "backend_route_drift":
		return a.tr("会话后端或模型已在其他窗口变更，已阻止旧流继续执行或写入", "Session backend or model changed in another window; blocked stale stream execution or write.")
	case "target_landed":
		return a.tr("目标已合并或废弃，不可继续写入", "Target is already merged or abandoned; cannot launch writable turns.")
	case "target_cleanup_active":
		return a.tr("目标正在清理或已清理，不可继续执行", "Target is being cleaned or already cleaned; cannot launch turns.")
	case "pending_rebind_tx", "rebind_in_progress":
		return a.tr("工作树重绑尚未完成提交，当前仅可只读查看", "Worktree rebind has not finished committing; read-only viewing only.")
	case "legacy_unstamped_worktree":
		return a.tr("历史工作树缺少实例标识，请先确认重新绑定", "Legacy worktree target lacks an instance ID; confirm rebind first.")
	case "worktree_detached_mismatch":
		return a.tr("会话与目标的工作树分支状态未同步，请重新确认重绑", "Session and target worktree branch state are out of sync; confirm to rebind.")
	case "session_not_found":
		return a.tr("会话已不存在或已被删除，已阻止操作执行", "Session no longer exists or was deleted; operation blocked.")
	case "target_run_rotated":
		return a.tr("会话关联的目标或运行代次已变更，已阻止操作执行", "Session target or run generation changed; operation blocked.")
	case "session_mismatch", "workdir_mismatch", "worktree_instance_mismatch", "worktree_gitdir_mismatch", "worktree_branch_mismatch", "worktree_identity_mismatch", "worktree_binding_unsynced", "repo_mismatch", "session_unavailable":
		return a.tr("会话与目标的工作树绑定状态未同步，请重新确认重绑", "Session and target worktree bindings are out of sync; confirm to rebind.")
	default:
		return a.tr("目标当前不可用，无法启动任务", "Target is currently unavailable; cannot launch task.")
	}
}

func (a *App) recordTurnRootSnapshot(mgr *ai.Manager, sessionID string) {
	a.recordTurnRootSnapshotForAdmission(mgr, sessionID, 0)
}

func (a *App) recordTurnRootSnapshotForAdmission(mgr *ai.Manager, sessionID string, turnIter int) {
	if a == nil || mgr == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	var (
		scope        ai.ScopeBinding
		visibleRoots []engine.RootIdentity
	)
	if activeScope, ok := mgr.ActiveTurnScopeBinding(sid); ok && activeScope.Captured {
		scope = activeScope.Clone()
		visibleRoots = activeScope.VisibleRoots()
	} else {
		captured, _ := mgr.CaptureSessionScopeBinding(sid)
		if captured.Captured {
			scope = captured.Clone()
			visibleRoots = captured.VisibleRoots()
		}
		if len(visibleRoots) == 0 {
			if curEng := a.activeEngine(); curEng != nil {
				if roots, _, err := curEng.CaptureAllRegisteredRootIdentities(); err == nil && len(roots) > 0 {
					visibleRoots = roots
				}
			}
		}
	}
	var rootsByDir map[string]engine.RootIdentity
	var rootsByID map[string]engine.RootIdentity
	if len(visibleRoots) > 0 {
		rootsByDir = make(map[string]engine.RootIdentity, len(visibleRoots)*2)
		rootsByID = make(map[string]engine.RootIdentity, len(visibleRoots))
		for _, id := range visibleRoots {
			if !id.Active {
				continue
			}
			if id.RawDir != "" {
				rootsByDir[safeCleanWorkspacePath(id.RawDir)] = id
			}
			if id.CanonDir != "" {
				rootsByDir[safeCleanWorkspacePath(id.CanonDir)] = id
			}
			if id.RootID != "" {
				rootsByID[id.RootID] = id
			}
		}
	}
	mgrSeq := mgr.InstanceSeq()
	sessEpoch := mgr.SessionEpoch(sid)
	a.syncMu.Lock()
	a.ai.turnRootSnapshotSeq++
	mySeq := a.ai.turnRootSnapshotSeq
	if a.ai.turnRootSnapshots == nil {
		a.ai.turnRootSnapshots = make(map[string]turnRootSnapshot)
	}
	a.ai.turnRootSnapshots[sid] = turnRootSnapshot{
		seq:          mySeq,
		mgrSeq:       mgrSeq,
		sessionEpoch: sessEpoch,
		turnIter:     turnIter,
		scope:        scope.Clone(),
		visibleRoots: append([]engine.RootIdentity(nil), visibleRoots...),
		rootsByDir:   rootsByDir,
		rootsByID:    rootsByID,
	}
	a.syncMu.Unlock()
	if exitCh := mgr.SessionExitChan(sid); exitCh != nil {
		go func(id string, seq uint64, ch <-chan struct{}) {
			<-ch
			a.clearTurnRootSnapshot(id, seq)
		}(sid, mySeq, exitCh)
	}
}

func (a *App) lookupTurnRootSnapshot(sessionID string) (turnRootSnapshot, bool) {
	return a.lookupTurnRootSnapshotForMgr(nil, sessionID)
}

func (a *App) lookupTurnRootSnapshotForMgr(mgr *ai.Manager, sessionID string) (turnRootSnapshot, bool) {
	if a == nil {
		return turnRootSnapshot{}, false
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return turnRootSnapshot{}, false
	}
	a.syncMu.Lock()
	var snap turnRootSnapshot
	var ok bool
	if a.ai.turnRootSnapshots != nil {
		snap, ok = a.ai.turnRootSnapshots[sid]
	}
	a.syncMu.Unlock()
	if !ok {
		return turnRootSnapshot{}, false
	}
	if mgr != nil {
		if snap.mgrSeq != 0 && mgr.InstanceSeq() != 0 && snap.mgrSeq != mgr.InstanceSeq() {
			return turnRootSnapshot{}, false
		}
		if curEp := mgr.SessionEpoch(sid); snap.sessionEpoch != 0 && curEp != 0 && snap.sessionEpoch != curEp {
			return turnRootSnapshot{}, false
		}
	}
	return snap, true
}

func (a *App) clearTurnRootSnapshot(sessionID string, expectedSeq uint64) {
	if a == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.ai.turnRootSnapshots == nil {
		return
	}
	if cur, ok := a.ai.turnRootSnapshots[sid]; ok && (expectedSeq == 0 || cur.seq == expectedSeq) {
		delete(a.ai.turnRootSnapshots, sid)
	}
}

func (a *App) canAdmitSessionTurn(mgr *ai.Manager, adm ai.TurnStartAdmission) error {
	if err := a.checkSessionTurnEligibility(mgr, adm.SessionID, true, adm); err != nil {
		return err
	}
	a.recordTurnRootSnapshotForAdmission(mgr, adm.SessionID, adm.TurnIter)
	return nil
}

func (a *App) canDequeueSessionFollowUp(mgr *ai.Manager, sessionID string) error {
	return a.checkSessionTurnEligibility(mgr, sessionID, false, ai.TurnStartAdmission{SessionID: sessionID})
}

func hasForeignAncestorOwner(hub *ai.Hub, winID, rawPath string) bool {
	if hub == nil {
		return false
	}
	anc := canonicalRawWorkspaceKey(rawPath)
	for anc != "" {
		if hub.EffectiveReviewAccess(anc, winID) != ai.AccessManage {
			return true
		}
		parent, _, ok := splitRawWorkspacePathLast(anc)
		if !ok || parent == anc {
			break
		}
		anc = parent
	}
	return false
}

func (a *App) checkWritableScopeAndRoots(
	hub *ai.Hub,
	winID string,
	targetSpec *ai.TargetSpec,
	snap ai.Session,
	hasFrozenAdm bool,
	adm ai.TurnStartAdmission,
	effDir string,
) error {
	curEng := a.activeEngine()
	var frozenScopeDir, snapScopeDir, frozenPrimaryDir, frozenWorkdir string
	if hasFrozenAdm {
		frozenScopeDir = resolveScopeRootDir(curEng, adm.ScopeRoot)
		frozenPrimaryDir = rawWorkspacePath(adm.PrimaryRoot)
		frozenWorkdir = rawWorkspacePath(adm.Workdir)
	}
	if snap.FollowActiveFile && !hasFrozenAdm {
		if targetSpec == nil || targetSpec.Location != ai.LocationWorktree {
			snapScopeDir = resolveScopeRootDir(curEng, a.aiEffectiveScope(snap))
		}
	} else {
		snapScopeDir = resolveScopeRootDir(curEng, snap.ScopeRoot)
	}

	if hub != nil {
		for _, root := range []string{frozenScopeDir, snapScopeDir, frozenPrimaryDir, frozenWorkdir, rawWorkspacePath(effDir)} {
			if root == "" {
				continue
			}
			if hub.EffectiveReviewAccess(hubAccessRootKey(root), winID) != ai.AccessManage || hasForeignAncestorOwner(hub, winID, root) {
				return newPreBackendRejectError("window_ownership_lost")
			}
		}
	}

	if curEng != nil {
		isWorktree := (targetSpec != nil && targetSpec.Location == ai.LocationWorktree) ||
			snap.BoundIsWorktree ||
			(!isEmptyWorkspacePath(snap.BoundWorkdir) && !sameRawWorkspaceDir(snap.BoundWorkdir, curEng.RootDir()))
		var activeBinding ai.ScopeBinding
		hasActiveBinding := false
		if !isWorktree && strings.TrimSpace(snap.ID) != "" {
			activeMgr := a.ai.mgrAtomic.Load()
			if activeMgr == nil {
				activeMgr = a.ai.mgr
			}
			if activeMgr != nil {
				if b, ok := activeMgr.ActiveTurnScopeBinding(snap.ID); ok && b.Captured {
					activeBinding = b
					hasActiveBinding = true
				}
			}
		}
		if hasActiveBinding {
			if err := activeBinding.Verify(curEng); err != nil {
				return newPreBackendRejectError("live_physical_dir_drift")
			}
		}
		for _, rootDir := range []string{frozenScopeDir, snapScopeDir} {
			if rootDir == "" {
				continue
			}
			rootID, err := curEng.CaptureRootIdentity(rootDir)
			if err != nil || !rootID.Active {
				return newPreBackendRejectError("live_physical_dir_drift")
			}
			if hasActiveBinding {
				if err := activeBinding.AuthorizeVisibleTarget(rootID); err != nil {
					return newPreBackendRejectError("scope_root_mismatch")
				}
				if err := curEng.VerifyRootInSet(rootID, activeBinding.VisibleRoots()); err != nil {
					return newPreBackendRejectError("live_physical_dir_drift")
				}
			}
			if err := curEng.VerifyRootIdentity(rootID); err != nil {
				return newPreBackendRejectError("live_physical_dir_drift")
			}
		}
	}

	if targetSpec != nil {
		targetDir := rawWorkspacePath(targetSpec.Workdir)
		targetRepo := rawWorkspacePath(targetSpec.RepoCanonicalID)
		matchesTarget := func(dir string) bool {
			if dir == "" {
				return true
			}
			if targetDir != "" && sameRawWorkspaceDir(dir, targetDir) {
				return true
			}
			if targetRepo != "" && sameRawWorkspaceDir(dir, targetRepo) {
				return true
			}
			return targetDir == "" && targetRepo == ""
		}
		if frozenScopeDir != "" && !matchesTarget(frozenScopeDir) {
			return newPreBackendRejectError("scope_root_mismatch")
		}
		if snapScopeDir != "" && !matchesTarget(snapScopeDir) {
			return newPreBackendRejectError("scope_root_mismatch")
		}
		if targetSpec.Location == ai.LocationLive && frozenPrimaryDir != "" && targetDir != "" && !sameRawWorkspaceDir(frozenPrimaryDir, targetDir) {
			return newPreBackendRejectError("scope_root_mismatch")
		}
	}
	return nil
}

func lexicalPathWithinWorkspaceDir(dir, target string) bool {
	if isEmptyWorkspacePath(dir) || isEmptyWorkspacePath(target) || containsRawDotDot(target) {
		return false
	}
	cleanDir := safeCleanWorkspacePath(dir)
	cleanTarget := safeCleanWorkspacePath(target)
	rel, err := filepath.Rel(cleanDir, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func (a *App) owningWorkspaceRootForPath(p string, cur *ai.TargetSpec, snap ai.Session) (owningRoot string, matchedRoot bool) {
	rawP := rawWorkspacePath(p)
	if rawP == "" {
		return "", false
	}
	// Check lexical non-".." containment in registered workspace roots FIRST
	// (matching Engine.RootForAbsPath) so a root directory replaced by a
	// symlink pointing at a sibling root (e.g. peer -> third) still attributes
	// "<peer>/file" to "peer" and fails physical RootIdentity verification.
	if !containsRawDotDot(rawP) {
		if curEng := a.activeEngine(); curEng != nil {
			bestLexLen := -1
			bestLexRoot := ""
			for _, r := range curEng.WorkspaceRoots() {
				d := rawWorkspacePath(r.Dir)
				if d == "" {
					continue
				}
				if lexicalPathWithinWorkspaceDir(d, rawP) {
					cleanD := safeCleanWorkspacePath(d)
					if len(cleanD) > bestLexLen {
						bestLexLen = len(cleanD)
						bestLexRoot = d
					}
				}
			}
			if bestLexRoot != "" {
				return bestLexRoot, true
			}
		}
	}
	var candidates []string
	if curEng := a.activeEngine(); curEng != nil {
		if rootDir := rawWorkspacePath(curEng.RootDir()); rootDir != "" {
			candidates = append(candidates, rootDir)
		}
		for _, r := range curEng.WorkspaceRoots() {
			if d := rawWorkspacePath(r.Dir); d != "" {
				candidates = append(candidates, d)
			}
		}
	}
	if cur != nil {
		if d := rawWorkspacePath(cur.Workdir); d != "" {
			candidates = append(candidates, d)
		}
		if d := rawWorkspacePath(cur.RepoCanonicalID); d != "" {
			candidates = append(candidates, d)
		}
	}
	if d := rawWorkspacePath(snap.BoundWorkdir); d != "" {
		candidates = append(candidates, d)
	}

	bestLen := -1
	bestRoot := ""
	for _, cand := range candidates {
		if !isPathWithinWorkspaceDir(rawP, cand) {
			continue
		}
		canonCand := canonicalRawWorkspaceKey(cand)
		if len(canonCand) > bestLen {
			bestLen = len(canonCand)
			bestRoot = cand
		}
	}
	if bestRoot != "" {
		return bestRoot, true
	}
	if info, err := os.Stat(rawP); err == nil && info.IsDir() {
		return rawP, false
	}
	if parent, _, ok := splitRawWorkspacePathLast(makeAbsRawWorkspacePath(rawP)); ok && parent != "" {
		return parent, false
	}
	return filepath.Dir(rawP), false
}

func sameRawOrEmptyDir(a, b string) bool {
	ra := rawWorkspacePath(a)
	rb := rawWorkspacePath(b)
	if ra == "" && rb == "" {
		return true
	}
	if ra == "" || rb == "" {
		return false
	}
	return sameRawWorkspaceDir(ra, rb)
}

func sessionPolicyRouteDrift(snap ai.Session, policy ai.SessionPolicyState) bool {
	if !policy.Initialized {
		return false
	}
	polBID := strings.TrimSpace(policy.BackendID)
	snapBID := strings.TrimSpace(snap.BackendID)
	if polBID != "" && snapBID != "" && polBID != snapBID {
		return true
	}
	polModel := strings.TrimSpace(policy.Model)
	snapModel := strings.TrimSpace(snap.Model)
	if polModel != snapModel &&
		!(polModel == "" && strings.EqualFold(snapModel, "default")) &&
		!(snapModel == "" && strings.EqualFold(polModel, "default")) {
		return true
	}
	if policy.ContextEpoch > snap.ContextEpoch {
		return true
	}
	return false
}

func sessionPolicyBindingDriftReason(snap ai.Session, policy ai.SessionPolicyState, checkScope bool) string {
	if !policy.Initialized {
		return ""
	}
	if strings.TrimSpace(policy.TargetID) != strings.TrimSpace(snap.TargetID) {
		return "target_run_rotated"
	}
	if !sameRawOrEmptyDir(policy.WorkspaceRoot, snap.WorkspaceRoot) ||
		!sameRawOrEmptyDir(policy.BoundWorkdir, snap.BoundWorkdir) {
		return "workdir_mismatch"
	}
	if !sameRawOrEmptyDir(policy.BoundRepoRoot, snap.BoundRepoRoot) {
		return "repo_mismatch"
	}
	snapBranch := strings.TrimSpace(snap.BoundWorktreeBranch)
	if snap.BoundWorktreeDetached {
		snapBranch = ""
	}
	if policy.BoundIsWorktree != snap.BoundIsWorktree ||
		!sameRawOrEmptyDir(policy.BoundWorktreeGitDir, snap.BoundWorktreeGitDir) ||
		strings.TrimSpace(policy.BoundWorktreeID) != strings.TrimSpace(snap.BoundWorktreeInstanceID) ||
		policy.BoundBranchDetached != snap.BoundWorktreeDetached ||
		strings.TrimSpace(policy.BoundBranch) != snapBranch {
		return "worktree_binding_unsynced"
	}
	if checkScope && policy.ScopeRoot != snap.ScopeRoot {
		return "scope_root_mismatch"
	}
	if checkScope && policy.FollowActiveFile != snap.FollowActiveFile {
		return "session_scope_follow_active_file_drift"
	}
	return ""
}

func queuedAttachmentsEqual(a, b []ai.ContextAttachment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func countMatchingPendingEntries(entries []ai.QueuedPrompt, text string, atts []ai.ContextAttachment) int {
	count := 0
	for _, q := range entries {
		if q.Text == text && queuedAttachmentsEqual(q.Attachments, atts) {
			count++
		}
	}
	return count
}

func (a *App) notifySessionUpdateError(err error) {
	if a == nil || err == nil {
		return
	}
	var detail string
	switch {
	case errors.Is(err, ai.ErrSessionVersionConflict):
		detail = a.tr("该会话已在其他窗口更新，当前修改未保存，请刷新后重试。", "This session was updated in another window; change was not saved.")
	case errors.Is(err, ai.ErrSessionReplaced):
		detail = a.tr("该会话已被删除或替换，无法保存更改。", "This session was deleted or replaced; cannot save changes.")
	case errors.Is(err, ai.ErrSessionPolicyDrift):
		detail = a.tr("会话策略已变更，当前操作被拒绝。", "Session policy changed; operation denied.")
	default:
		detail = err.Error()
	}
	a.statusMsg = detail
	a.notifyToast(a.tr("无法更新会话设置", "Session Update Failed"), detail, "error")
}

// backfillLegacyEmptyApproval populates an empty legacy Approval field with
// pol without ever relaxing a stricter or explicit policy already committed on
// disk (for example ApprovalReadOnly / dontAsk saved by another window).
func (a *App) backfillLegacyEmptyApproval(mgr *ai.Manager, sessionID string, pol ai.ApprovalPolicy) error {
	if mgr == nil || strings.TrimSpace(sessionID) == "" || pol == "" {
		return nil
	}
	if live, ok := mgr.LatestEffectivePolicy(sessionID); ok && live.Initialized {
		if live.Deleted {
			return ai.ErrSessionReplaced
		}
		if live.ForceReadOnly || live.Approval != "" {
			// Another window (or disk) already holds an explicit approval or
			// ForceReadOnly contract; never backfill or relax it.
			return nil
		}
	}
	return mgr.UpdateSessionErr(sessionID, func(s *ai.Session) {
		if s.ForceReadOnly || s.Approval != "" {
			return
		}
		s.Approval = pol
	})
}

func (a *App) canToolWritePaths(mgr *ai.Manager, sessionID, toolName string, resolvedPaths []string) error {
	deny := func(reason string) error {
		return fmt.Errorf("write denied (%s): %s", reason, a.launchIneligibleMessage(reason))
	}
	if a == nil || mgr == nil || a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
		return deny("window_or_manager_inactive")
	}
	snap, ok := mgr.SessionSnapshot(sessionID)
	if !ok {
		return deny("session_not_found")
	}
	policy, hasPolicy := mgr.LatestEffectivePolicy(sessionID)
	if hasPolicy && policy.Initialized {
		if policy.Deleted {
			return deny("session_not_found")
		}
		if policy.PendingRebind {
			return deny("rebind_in_progress")
		}
		if policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan {
			return deny("session_readonly_drift")
		}
		if reason := sessionPolicyBindingDriftReason(snap, policy, true); reason != "" {
			return deny(reason)
		}
		if sessionPolicyRouteDrift(snap, policy) {
			return deny("backend_route_drift")
		}
	}
	if snap.ForceReadOnly || snap.Mode == ai.ModeAsk || snap.Mode == ai.ModePlan {
		return deny("session_readonly_drift")
	}
	effApproval := snap.Approval
	if hasPolicy && policy.Initialized {
		effApproval = ai.StricterApprovalPolicy(effApproval, policy.Approval)
	}
	if effApproval == ai.ApprovalReadOnly {
		return deny("session_readonly_drift")
	}
	if err := a.verifyLiveTargetPhysicalIdentityForMgr(mgr, sessionID); err != nil {
		a.interruptLiveTargetOnPhysicalDriftForMgr(mgr, sessionID, err.Error())
		return deny("live_physical_dir_drift")
	}
	hub := a.appHub()
	winID := a.windowID()
	if hub == nil {
		return nil
	}

	tid := strings.TrimSpace(snap.TargetID)
	expTID, expRunID, hasActiveRun := lookupActiveTurnRun(sessionID)
	if tid == "" {
		tid = strings.TrimSpace(expTID)
	}
	if tid == "" {
		if linked := a.linkedTargetForSessionInHub(hub, snap); linked != nil {
			tid = strings.TrimSpace(linked.TargetID)
		}
	}
	var cur *ai.TargetSpec
	if tid != "" {
		if hasActiveRun && expTID != "" && tid != expTID {
			return deny("target_run_rotated")
		}
		cur = hub.Target(tid)
		if cur == nil {
			return deny("target_removed")
		}
		if hasActiveRun && expRunID != "" && cur.RunID != expRunID {
			return deny("target_run_rotated")
		}
		if ai.HasPendingRebindTx(cur) {
			return deny("pending_rebind_tx")
		}
		if cur.Permission == ai.PermReadOnly {
			return deny("target_read_only")
		}
		if cur.Availability != "" && cur.Availability != ai.AvailAvailable {
			return deny("target_unavailable")
		}
		if cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone {
			return deny("target_cleanup_active")
		}
		if cur.LandState != "" && cur.LandState != ai.LandNone {
			return deny("target_landed")
		}
		if cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted || cur.ExecState == ai.ExecStopping || cur.ExecState.IsTerminal() {
			return deny("target_inactive")
		}
		if ai.EffectiveDeleteAccess(hub, cur, winID) != ai.AccessManage {
			return deny("window_ownership_lost")
		}
		if cur.Location == ai.LocationLive {
			slotDir := ""
			if h := lookupLiveRunHandle(cur.TargetID, cur.RunID); h != nil {
				slotDir = rawWorkspacePath(h.workdir)
			}
			if slotDir == "" {
				slotDir = canonicalRawWorkspaceKey(cur.Workdir)
			}
			if slotDir == "" {
				slotDir = canonicalRawWorkspaceKey(cur.RepoCanonicalID)
			}
			if slotDir != "" && !hub.Scheduler().IsActiveHolder(slotDir, cur.TargetID, cur.RunID) {
				return deny("live_write_slot_lost")
			}
		}
	}

	checkPaths := resolvedPaths
	if len(checkPaths) == 0 {
		fallback := rawWorkspacePath(snap.BoundWorkdir)
		if fallback == "" && cur != nil {
			fallback = rawWorkspacePath(cur.Workdir)
		}
		if fallback == "" {
			fallback = rawWorkspacePath(snap.WorkspaceRoot)
		}
		if fallback == "" {
			if curEng := a.activeEngine(); curEng != nil {
				fallback = rawWorkspacePath(curEng.RootDir())
			}
		}
		if fallback != "" {
			checkPaths = []string{fallback}
		}
	}

	curEng := a.activeEngine()
	isWorktreeSession := (cur != nil && cur.Location == ai.LocationWorktree) ||
		snap.BoundIsWorktree ||
		(!isEmptyWorkspacePath(snap.BoundWorkdir) && curEng != nil && !sameRawWorkspaceDir(snap.BoundWorkdir, curEng.RootDir()))
	activeBinding, hasActiveBinding := mgr.ActiveTurnScopeBinding(sessionID)
	turnSnap, hasTurnSnap := a.lookupTurnRootSnapshotForMgr(mgr, sessionID)
	var frozenScope ai.ScopeBinding
	hasFrozenScope := false
	if hasActiveBinding && activeBinding.Captured {
		frozenScope = activeBinding
		hasFrozenScope = true
	} else if hasTurnSnap && turnSnap.scope.Captured {
		frozenScope = turnSnap.scope
		hasFrozenScope = true
	}
	if hasFrozenScope && snap.ScopeEpoch != frozenScope.ScopeEpoch {
		return deny("scope_root_mismatch")
	}
	scopeEng := curEng
	if hasFrozenScope && frozenScope.EngineRef != nil && isWorktreeSession {
		scopeEng = frozenScope.EngineRef
	}
	if scopeEng != nil && hasFrozenScope {
		if err := frozenScope.Verify(scopeEng); err != nil {
			return deny("live_physical_dir_drift")
		}
	}

	for _, rawP := range checkPaths {
		p := rawWorkspacePath(rawP)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			base := rawWorkspacePath(snap.BoundWorkdir)
			if base == "" && cur != nil {
				base = rawWorkspacePath(cur.Workdir)
			}
			if base == "" {
				base = rawWorkspacePath(snap.WorkspaceRoot)
			}
			if base == "" {
				if curEng != nil {
					base = rawWorkspacePath(curEng.RootDir())
				}
			}
			if base != "" {
				p = filepath.Join(base, filepath.FromSlash(p))
			}
		}

		owningRoot, matchedRoot := a.owningWorkspaceRootForPath(p, cur, snap)
		if curEng != nil && !isWorktreeSession {
			preserveLeafTool := toolName == "git_stage" || toolName == "workspace_delete_path" || toolName == "workspace_rename_path"
			verifyTargetInRoot := func(id engine.RootIdentity) error {
				if preserveLeafTool {
					return curEng.VerifyLeafPathInRootIdentity(p, id)
				}
				return curEng.VerifyPathInRootIdentity(p, id)
			}
			switch {
			case hasFrozenScope:
				visibleRoots := frozenScope.VisibleRoots()
				if len(visibleRoots) == 0 {
					return deny("scope_root_mismatch")
				}
				liveRoot, err := curEng.CaptureRootIdentityForPath(p)
				if err != nil {
					return deny("live_physical_dir_drift")
				}
				if err := frozenScope.AuthorizeVisibleTarget(liveRoot); err != nil {
					return deny("scope_root_mismatch")
				}
				if err := curEng.VerifyRootInSet(liveRoot, visibleRoots); err != nil {
					return deny("live_physical_dir_drift")
				}
				if err := verifyTargetInRoot(liveRoot); err != nil {
					return deny("live_physical_dir_drift")
				}
			case hasTurnSnap:
				// NEVER call curEng.CaptureRootIdentity(owningRoot) to authorize a root
				// missing from the frozen turn root snapshot.
				if !matchedRoot || owningRoot == "" {
					return deny("scope_root_mismatch")
				}
				cleanOwner := safeCleanWorkspacePath(owningRoot)
				pinnedRoot, ok := turnSnap.rootsByDir[cleanOwner]
				if !ok || !pinnedRoot.Active {
					return deny("scope_root_mismatch")
				}
				if len(turnSnap.visibleRoots) > 0 {
					if err := curEng.VerifyRootInSet(pinnedRoot, turnSnap.visibleRoots); err != nil {
						return deny("live_physical_dir_drift")
					}
				}
				if err := verifyTargetInRoot(pinnedRoot); err != nil {
					return deny("live_physical_dir_drift")
				}
			default:
				// Direct check outside an active turn: fail closed on identity errors.
				if matchedRoot && owningRoot != "" {
					liveID, err := curEng.CaptureRootIdentity(owningRoot)
					if err != nil || !liveID.Active {
						return deny("live_physical_dir_drift")
					}
					if err := verifyTargetInRoot(liveID); err != nil {
						return deny("live_physical_dir_drift")
					}
				}
			}
		}
		ownerKey := hubAccessRootKey(owningRoot)
		if ownerKey != "" && hub.EffectiveReviewAccess(ownerKey, winID) != ai.AccessManage {
			return deny("window_ownership_lost")
		}
		// Unconditionally walk every ancestor directory from the resolved
		// target path upward so a nested repository or subdirectory owned by
		// another window (even when NOT registered in this window's
		// WorkspaceRoots, and even when this window owns the outer parent root)
		// cannot be mutated.
		if hasForeignAncestorOwner(hub, winID, p) {
			return deny("window_ownership_lost")
		}

		if cur != nil {
			if cur.Location == ai.LocationWorktree {
				wtDir := rawWorkspacePath(cur.Workdir)
				if wtDir != "" && !isPathWithinWorkspaceDir(p, wtDir) {
					return deny("scope_root_mismatch")
				}
			} else {
				targetDir := rawWorkspacePath(cur.Workdir)
				if targetDir == "" {
					targetDir = rawWorkspacePath(cur.RepoCanonicalID)
				}
				if targetDir != "" {
					if !isPathWithinWorkspaceDir(p, targetDir) {
						return deny("scope_root_mismatch")
					}
					if matchedRoot && !sameRawWorkspaceDir(owningRoot, targetDir) &&
						(rawWorkspacePath(cur.RepoCanonicalID) == "" || !sameRawWorkspaceDir(owningRoot, cur.RepoCanonicalID)) {
						return deny("scope_root_mismatch")
					}
				}
			}
		}
	}
	return nil
}

func (a *App) checkSessionTurnEligibility(mgr *ai.Manager, sessionID string, hasFrozenAdm bool, adm ai.TurnStartAdmission) error {
	if a == nil || mgr == nil || a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
		return newPreBackendRejectError("window_or_manager_inactive")
	}
	snap, ok := mgr.SessionSnapshot(sessionID)
	if !ok {
		return newPreBackendRejectError("session_not_found")
	}
	policy, hasPolicy := mgr.LatestEffectivePolicy(sessionID)
	effForceReadOnly := snap.ForceReadOnly
	effMode := snap.Mode
	effApproval := snap.Approval
	if hasPolicy && policy.Initialized {
		if policy.Deleted {
			return newPreBackendRejectError("session_not_found")
		}
		if policy.PendingRebind {
			return newPreBackendRejectError("rebind_in_progress")
		}
		if policy.ForceReadOnly {
			effForceReadOnly = true
		}
		if policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan {
			effMode = policy.Mode
		}
		effApproval = ai.StricterApprovalPolicy(effApproval, policy.Approval)
	}
	localWantWritable := !snap.ForceReadOnly && snap.Mode != ai.ModeAsk && snap.Mode != ai.ModePlan && snap.Approval != ai.ApprovalReadOnly
	sessionWantWritable := !effForceReadOnly && effMode != ai.ModeAsk && effMode != ai.ModePlan && effApproval != ai.ApprovalReadOnly
	approvalTightened := hasFrozenAdm && adm.Writable && adm.Approval != "" && ai.StricterApprovalPolicy(adm.Approval, effApproval) != adm.Approval
	if hasFrozenAdm && adm.Writable && effForceReadOnly {
		return newPreBackendRejectError("session_readonly_drift")
	}
	wantWritable := sessionWantWritable
	if hasFrozenAdm {
		// If the frozen TurnRequest can perform writes, mutating the mutable
		// session (locally or across windows) to ForceReadOnly/ModeAsk/ModePlan/
		// ApprovalReadOnly mid-flight MUST NOT grant a read-only exemption.
		wantWritable = adm.Writable || sessionWantWritable
	} else if localWantWritable && !sessionWantWritable {
		return newPreBackendRejectError("session_readonly_drift")
	}
	if hasPolicy && policy.Initialized {
		if reason := sessionPolicyBindingDriftReason(snap, policy, wantWritable); reason != "" {
			return newPreBackendRejectError(reason)
		}
		if sessionPolicyRouteDrift(snap, policy) {
			return newPreBackendRejectError("backend_route_drift")
		}
	}
	if err := a.verifyLiveTargetPhysicalIdentityForMgr(mgr, sessionID); err != nil {
		a.interruptLiveTargetOnPhysicalDriftForMgr(mgr, sessionID, err.Error())
		return newPreBackendRejectError("live_physical_dir_drift")
	}
	isDelivery := hasFrozenAdm && strings.TrimSpace(adm.DeliveryID) != ""
	curEng := a.activeEngine()
	hub := a.appHub()
	winID := a.windowID()
	effDir := rawWorkspacePath(snap.BoundWorkdir)
	if effDir == "" {
		effDir = rawWorkspacePath(snap.WorkspaceRoot)
	}
	if effDir == "" && hasFrozenAdm {
		if d := rawWorkspacePath(adm.Workdir); d != "" {
			effDir = d
		} else if d := rawWorkspacePath(adm.PrimaryRoot); d != "" {
			effDir = d
		} else if d := resolveScopeRootDir(curEng, adm.ScopeRoot); d != "" {
			effDir = d
		}
	}
	if effDir == "" && curEng != nil {
		effDir = rawWorkspacePath(curEng.RootDir())
	}
	if hub == nil {
		if hasFrozenAdm && adm.Writable && (!sessionWantWritable || approvalTightened) {
			return newPreBackendRejectError("session_readonly_drift")
		}
		return nil
	}
	tid := strings.TrimSpace(snap.TargetID)
	expTID, expRunID, hasActiveRun := lookupActiveTurnRun(sessionID)
	if tid == "" {
		tid = strings.TrimSpace(expTID)
	}
	if tid == "" {
		if linked := a.linkedTargetForSessionInHub(hub, snap); linked != nil {
			tid = strings.TrimSpace(linked.TargetID)
		}
	}
	if tid != "" {
		if hasActiveRun && expTID != "" && tid != expTID {
			return newPreBackendRejectError("target_run_rotated")
		}
		cur := hub.Target(tid)
		if cur == nil {
			return newPreBackendRejectError("target_removed")
		}
		if hasActiveRun && expRunID != "" && cur.RunID != expRunID {
			return newPreBackendRejectError("target_run_rotated")
		}
		if cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted || cur.ExecState == ai.ExecStopping {
			return newPreBackendRejectError("target_inactive")
		}
		if cur.ExecState.IsTerminal() && (wantWritable || cur.ExecState != ai.ExecCompleted) {
			return newPreBackendRejectError("target_inactive")
		}
		if effDir == "" {
			effDir = rawWorkspacePath(cur.Workdir)
		}
		if wantWritable {
			if ai.HasPendingRebindTx(cur) {
				return newPreBackendRejectError("pending_rebind_tx")
			}
			if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, cur, snap.ID, effDir, true); !ok {
				return newPreBackendRejectError(reason)
			}
			if err := a.checkWritableScopeAndRoots(hub, winID, cur, snap, hasFrozenAdm, adm, effDir); err != nil {
				return err
			}
			if hasFrozenAdm {
				curDir := rawWorkspacePath(cur.Workdir)
				if curDir == "" {
					curDir = rawWorkspacePath(cur.RepoCanonicalID)
				}
				if admWD := rawWorkspacePath(adm.Workdir); admWD != "" && curDir != "" && !sameRawWorkspaceDir(admWD, curDir) {
					return newPreBackendRejectError("workdir_mismatch")
				}
			}
			if cur.Location == ai.LocationWorktree {
				if cur.WorktreeDetached != snap.BoundWorktreeDetached {
					return newPreBackendRejectError("worktree_detached_mismatch")
				}
				sessInst := strings.TrimSpace(snap.BoundWorktreeInstanceID)
				hubInst := strings.TrimSpace(cur.WorktreeInstanceID)
				if sessInst != "" && hubInst != sessInst {
					return newPreBackendRejectError("worktree_binding_unsynced")
				}
				if snap.BoundWorktreeDetached || cur.WorktreeDetached {
					wtDir := rawWorkspacePath(cur.Workdir)
					if wtDir == "" {
						wtDir = effDir
					}
					if wtDir != "" && hubInst != "" {
						if _, _, _, err := ai.VerifyWorktreeInstanceFull(wtDir, cur.RepoCanonicalID, cur.WorktreeGitDir, hubInst, "", true); err != nil {
							return newPreBackendRejectError("worktree_identity_mismatch")
						}
					}
				}
			}
			if cur.Location == ai.LocationLive {
				slotDir := ""
				h := lookupLiveRunHandle(cur.TargetID, cur.RunID)
				if h != nil {
					slotDir = rawWorkspacePath(h.workdir)
				}
				if slotDir == "" {
					slotDir = canonicalRawWorkspaceKey(effDir)
				}
				if slotDir == "" {
					slotDir = canonicalRawWorkspaceKey(cur.Workdir)
				}
				if slotDir == "" {
					slotDir = canonicalRawWorkspaceKey(cur.RepoCanonicalID)
				}
				if slotDir != "" && !hub.Scheduler().IsActiveHolder(slotDir, cur.TargetID, cur.RunID) {
					return newPreBackendRejectError("live_write_slot_lost")
				}
				if h != nil && h.isCancelRequested() {
					return newPreBackendRejectError("live_run_canceled")
				}
			}
			if hasFrozenAdm && adm.Writable && (!sessionWantWritable || approvalTightened) {
				return newPreBackendRejectError("session_readonly_drift")
			}
		} else {
			// Read-only managed target (including cross-repo read-only delegated
			// children): reachable ONLY when both the frozen request (if any) and
			// current session are read-only. Do not block on foreign-window
			// AccessManage for ordinary read-only turns, while still enforcing
			// target availability, cleanup/land state, and parent ownership for
			// delivery injections.
			if cur.Availability != "" && cur.Availability != ai.AvailAvailable {
				return newPreBackendRejectError("target_unavailable")
			}
			if cur.CleanupState != "" && cur.CleanupState != ai.CleanupNone {
				return newPreBackendRejectError("target_cleanup_active")
			}
			if cur.LandState != "" && cur.LandState != ai.LandNone {
				return newPreBackendRejectError("target_landed")
			}
			if isDelivery && ai.EffectiveDeleteAccess(hub, cur, winID) != ai.AccessManage {
				return newPreBackendRejectError("window_ownership_lost")
			}
		}
		if !hasActiveRun && mgr.IsRunning(sessionID) && strings.TrimSpace(cur.TargetID) != "" && strings.TrimSpace(cur.RunID) != "" {
			rtid := strings.TrimSpace(cur.TargetID)
			rrid := strings.TrimSpace(cur.RunID)
			registerActiveTurnRun(sessionID, rtid, rrid)
			exitCh := mgr.SessionExitChan(sessionID)
			go func(sid, runID string, ch <-chan struct{}) {
				<-ch
				unregisterActiveTurnRun(sid, runID)
			}(sessionID, rrid, exitCh)
		}
		return nil
	}
	if wantWritable || isDelivery {
		if effDir != "" && hub.EffectiveReviewAccess(hubAccessRootKey(effDir), winID) != ai.AccessManage {
			return newPreBackendRejectError("window_ownership_lost")
		}
		if repoRoot := rawWorkspacePath(snap.BoundRepoRoot); repoRoot != "" && !sameRawWorkspaceDir(repoRoot, effDir) && hub.EffectiveReviewAccess(hubAccessRootKey(repoRoot), winID) != ai.AccessManage {
			return newPreBackendRejectError("window_ownership_lost")
		}
		if err := a.checkWritableScopeAndRoots(hub, winID, nil, snap, hasFrozenAdm, adm, effDir); err != nil {
			return err
		}
	}
	if hasFrozenAdm && adm.Writable && (!sessionWantWritable || approvalTightened) {
		return newPreBackendRejectError("session_readonly_drift")
	}
	return nil
}

func (a *App) isSessionContractReadOnly(snap ai.Session) bool {
	if snap.ForceReadOnly {
		return true
	}
	if a != nil && a.ai.mgr != nil && strings.TrimSpace(snap.ID) != "" {
		if live, ok := a.ai.mgr.LatestEffectivePolicy(snap.ID); ok && live.Initialized && live.ForceReadOnly {
			return true
		}
	}
	if spec := a.linkedTargetForSession(snap); spec != nil && spec.Permission == ai.PermReadOnly {
		return true
	}
	return false
}

func (a *App) refuseReadOnlyModeEscalation() {
	msg := a.tr("只读目标不可直接切换为可写模式，请新建可写任务", "Read-only targets cannot be switched to writable mode; please start a new writable task.")
	a.statusMsg = msg
	a.notifyToast(a.tr("只读目标已锁定", "Read-Only Target Locked"), msg, "info")
}

func invalidateTargetVerificationCAS(hub *ai.Hub, targetID string) {
	if hub == nil || strings.TrimSpace(targetID) == "" {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		cur := hub.Target(targetID)
		if cur == nil {
			return
		}
		if cur.VerifyState != ai.VerifyPassed && cur.VerifyState != ai.VerifyVerifying && cur.LastVerifySnapshot == nil && cur.ActiveVerifyOpID == "" {
			return
		}
		prevVer := cur.Version
		expectedRunID := cur.RunID
		cur.InvalidateVerification()
		cur.Version = prevVer + 1
		cur.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(cur, expectedRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
			return
		}
	}
}

func updateTargetExecStateCASRun(hub *ai.Hub, targetID, expectedRunID string, state ai.ExecutionState) {
	if hub == nil || strings.TrimSpace(targetID) == "" {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		cur := hub.Target(targetID)
		if cur == nil || (expectedRunID != "" && cur.RunID != expectedRunID) {
			return
		}
		if cur.ExecState == state {
			return
		}
		// Never let a racing ExecStopping, ExecCanceled, or ExecCompleted
		// overwrite an ExecInterrupted state for the same RunID, and force
		// ExecInterrupted if the active liveRunHandle recorded physical drift.
		if cur.ExecState == ai.ExecInterrupted {
			return
		}
		nextState := state
		if nextState == ai.ExecStopping || nextState == ai.ExecCanceled || nextState == ai.ExecCompleted {
			if h := lookupLiveRunHandle(targetID, cur.RunID); h != nil && h.isPhysicalDrifted() {
				if nextState == ai.ExecStopping {
					return
				}
				nextState = ai.ExecInterrupted
			}
		}
		if cur.ExecState == nextState {
			return
		}
		prevVer := cur.Version
		cur.ExecState = nextState
		cur.Version = prevVer + 1
		cur.UpdatedAt = time.Now()
		if err := hub.UpsertTargetCASRun(cur, cur.RunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
			return
		}
	}
}

func (a *App) isLiveLaunching(targetID string) bool {
	if a == nil || strings.TrimSpace(targetID) == "" {
		return false
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return a.ai.liveLaunching != nil && a.ai.liveLaunching[targetID]
}

func (a *App) enqueueLivePendingFollowUpLocked(targetID, prompt string, attach []ai.ContextAttachment, origin unsentPromptOrigin) {
	if a.ai.livePendingFollowUps == nil {
		a.ai.livePendingFollowUps = make(map[string][]ai.QueuedPrompt)
	}
	a.ai.livePendingFollowUpSeq++
	qid := fmt.Sprintf("live-q-%d", a.ai.livePendingFollowUpSeq)
	a.ai.livePendingFollowUps[targetID] = append(a.ai.livePendingFollowUps[targetID], ai.QueuedPrompt{
		ID:          qid,
		Text:        prompt,
		Attachments: slices.Clone(attach),
		QueuedAt:    time.Now(),
	})
	if a.ai.livePendingFollowUpTargets == nil {
		a.ai.livePendingFollowUpTargets = make(map[string]map[string]liveFollowUpTargetMeta)
	}
	if a.ai.livePendingFollowUpTargets[targetID] == nil {
		a.ai.livePendingFollowUpTargets[targetID] = make(map[string]liveFollowUpTargetMeta)
	}
	originCopy := origin
	originCopy.Scope = origin.Scope.Clone()
	a.ai.livePendingFollowUpTargets[targetID][qid] = liveFollowUpTargetMeta{
		captured:         originCopy.HasOrigin && originCopy.ContextEpochCaptured,
		sessionEpoch:     originCopy.SessionEpoch,
		backendID:        strings.TrimSpace(originCopy.BackendID),
		backendInst:      originCopy.BackendInst,
		missingAtQueue:   originCopy.MissingAtQueue || originCopy.BackendInst == nil,
		model:            strings.TrimSpace(originCopy.Model),
		contextEpoch:     originCopy.ContextEpoch,
		scopeRoot:        originCopy.ScopeRoot,
		followActiveFile: originCopy.FollowActiveFile,
		scopeEpoch:       originCopy.ScopeEpoch,
		scope:            originCopy.Scope.Clone(),
		origin:           originCopy,
	}
}

func (a *App) clearLivePendingFollowUpsLocked(targetID string) []ai.QueuedPrompt {
	var items []ai.QueuedPrompt
	if a.ai.livePendingFollowUps != nil {
		items = a.ai.livePendingFollowUps[targetID]
		delete(a.ai.livePendingFollowUps, targetID)
	}
	if a.ai.livePendingFollowUpTargets != nil {
		delete(a.ai.livePendingFollowUpTargets, targetID)
	}
	return items
}

func (a *App) takeLivePendingFollowUpsWithMetaLocked(targetID string) ([]ai.QueuedPrompt, map[string]liveFollowUpTargetMeta) {
	var items []ai.QueuedPrompt
	var meta map[string]liveFollowUpTargetMeta
	if a.ai.livePendingFollowUps != nil {
		items = a.ai.livePendingFollowUps[targetID]
		delete(a.ai.livePendingFollowUps, targetID)
	}
	if a.ai.livePendingFollowUpTargets != nil {
		meta = a.ai.livePendingFollowUpTargets[targetID]
		delete(a.ai.livePendingFollowUpTargets, targetID)
	}
	return items, meta
}

func (a *App) takeLivePendingFollowUpsWithMeta(targetID string) ([]ai.QueuedPrompt, map[string]liveFollowUpTargetMeta) {
	if a == nil || strings.TrimSpace(targetID) == "" {
		return nil, nil
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return a.takeLivePendingFollowUpsWithMetaLocked(targetID)
}

func resolveManagedLiveFollowUps(mgr *ai.Manager, sessID string, items []ai.QueuedPrompt, meta map[string]liveFollowUpTargetMeta, fallbackBackendID string) (eligible []ai.QueuedPrompt, stale []ai.QueuedPrompt, resolvedBackendID string, resolvedInst ai.Backend, resolvedModel string, resolvedContextEpoch uint64) {
	if len(items) == 0 {
		return nil, nil, strings.TrimSpace(fallbackBackendID), nil, "", 0
	}
	curBID := strings.TrimSpace(fallbackBackendID)
	curModel := ""
	var curContextEpoch uint64
	hasSnap := false
	policyBlocked := false
	if mgr != nil {
		var curSnap ai.Session
		if s, ok := mgr.SessionSnapshot(sessID); ok {
			curSnap = s
			hasSnap = true
			if strings.TrimSpace(curSnap.BackendID) != "" {
				curBID = strings.TrimSpace(curSnap.BackendID)
			}
			curModel = strings.TrimSpace(curSnap.Model)
			curContextEpoch = curSnap.ContextEpoch
		}
		if policy, hasPolicy := mgr.LatestEffectivePolicy(sessID); hasPolicy && policy.Initialized {
			if policy.Deleted || policy.PendingRebind {
				policyBlocked = true
			} else if hasSnap && sessionPolicyRouteDrift(curSnap, policy) {
				policyBlocked = true
			} else if !hasSnap {
				if strings.TrimSpace(policy.BackendID) != "" && curBID != "" && strings.TrimSpace(policy.BackendID) != curBID {
					policyBlocked = true
				}
			}
		}
	}
	var curInst ai.Backend
	var curSessEpoch uint64
	var curScopeRoot string
	var curFollow bool
	var curScopeEpoch uint64
	var curScope ai.ScopeBinding
	var curScopeErr error
	if mgr != nil {
		if curBID != "" {
			curInst = mgr.Backend(curBID)
		}
		curSessEpoch = mgr.SessionEpoch(sessID)
		if s, ok := mgr.SessionSnapshot(sessID); ok {
			curScopeRoot = s.ScopeRoot
			curFollow = s.FollowActiveFile
			curScopeEpoch = s.ScopeEpoch
		}
		if policy, hasPolicy := mgr.LatestEffectivePolicy(sessID); hasPolicy && policy.Initialized {
			if policy.ScopeEpoch > curScopeEpoch {
				curScopeEpoch = policy.ScopeEpoch
			}
			if hasSnap && (policy.ScopeRoot != curScopeRoot || policy.FollowActiveFile != curFollow) {
				policyBlocked = true
			}
		}
		curScope, curScopeErr = mgr.CaptureSessionScopeBinding(sessID)
	}
	for _, q := range items {
		q.Attachments = slices.Clone(q.Attachments)
		compatible := !policyBlocked && curInst != nil && curBID != "" && (mgr == nil || hasSnap)
		if compatible {
			if meta == nil || q.ID == "" {
				compatible = false
			} else if m, ok := meta[q.ID]; !ok {
				compatible = false
			} else {
				if !m.captured || m.missingAtQueue || m.backendInst == nil || m.backendInst != curInst {
					compatible = false
				}
				if m.backendID != curBID {
					compatible = false
				}
				if !sameEffectiveModelUI(m.model, curModel) {
					compatible = false
				}
				if m.contextEpoch != curContextEpoch {
					compatible = false
				}
				if m.sessionEpoch != 0 && curSessEpoch != 0 && m.sessionEpoch != curSessEpoch {
					compatible = false
				}
				if hasSnap && (m.scopeRoot != curScopeRoot || m.followActiveFile != curFollow) {
					compatible = false
				}
				if hasSnap && m.origin.HasScopeEpoch && m.scopeEpoch != curScopeEpoch {
					compatible = false
				}
				itemScope := m.scope
				if !itemScope.Captured {
					itemScope = m.origin.Scope
				}
				if compatible && itemScope.Captured && mgr != nil {
					if curScopeErr != nil || !curScope.Captured || !itemScope.Equal(curScope) {
						compatible = false
					}
				}
			}
		}
		if compatible {
			eligible = append(eligible, q)
		} else {
			stale = append(stale, q)
		}
	}
	return eligible, stale, curBID, curInst, curModel, curContextEpoch
}

func recoveredItemsFromManagedLiveFollowUps(items []ai.QueuedPrompt, meta map[string]liveFollowUpTargetMeta, targetID, runID string, fallbackOrigin unsentPromptOrigin) []RecoveredComposerItem {
	if len(items) == 0 {
		return nil
	}
	recs := make([]RecoveredComposerItem, 0, len(items))
	for _, q := range items {
		qCopy := q
		qCopy.Attachments = slices.Clone(q.Attachments)
		origin := fallbackOrigin
		if meta != nil {
			if m, ok := meta[q.ID]; ok && m.origin.HasOrigin {
				origin = m.origin
			}
		}
		recs = append(recs, RecoveredComposerItem{
			Item:     qCopy,
			Origin:   origin,
			TargetID: targetID,
			RunID:    runID,
		})
	}
	return recs
}

func (a *App) takeLivePendingFollowUps(targetID string) []ai.QueuedPrompt {
	if a == nil || strings.TrimSpace(targetID) == "" {
		return nil
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return a.clearLivePendingFollowUpsLocked(targetID)
}

func (a *App) handleAsyncPreBackendCancelItems(mgr *ai.Manager, sessionID string, items []ai.QueuedItem, cancelErr error) {
	if a == nil || mgr == nil || a.winClosed.Load() || mgr.IsClosed() || len(items) == 0 {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	cloned := make([]ai.QueuedItem, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.Prompt.Text) == "" && len(it.Prompt.Attachments) == 0 {
			continue
		}
		cp := it
		cp.Prompt.Attachments = slices.Clone(it.Prompt.Attachments)
		if cp.Prompt.QueuedAt.IsZero() {
			cp.Prompt.QueuedAt = time.Now()
		}
		cloned = append(cloned, cp)
	}
	if len(cloned) == 0 {
		return
	}
	if len(cloned) > 1 {
		slices.SortStableFunc(cloned, func(x, y ai.QueuedItem) int {
			if x.Seq < y.Seq {
				return -1
			}
			if x.Seq > y.Seq {
				return 1
			}
			return 0
		})
	}

	var (
		hasSendMeta bool
		sendMeta    asyncSendOrigin
	)
	if len(cloned) == 1 {
		a.syncMu.Lock()
		if a.ai.asyncSendOrigins != nil {
			if entry, ok := a.ai.asyncSendOrigins[sid]; ok && entry.mgr == mgr && entry.prompt == cloned[0].Prompt.Text {
				sendMeta = entry
				hasSendMeta = true
			}
		}
		a.syncMu.Unlock()
	}

	var (
		snapPtr *ai.Session
		spec    *ai.TargetSpec
	)
	if snap, ok := mgr.SessionSnapshot(sid); ok {
		snapCopy := snap
		snapPtr = &snapCopy
		spec = a.linkedTargetForSession(snap)
	}

	recs := make([]RecoveredComposerItem, 0, len(cloned))
	var failClosedPrompts []ai.QueuedPrompt
	identityInvalid := false
	if hasSendMeta && sendMeta.epoch != 0 && mgr.SessionEpoch(sid) != sendMeta.epoch {
		identityInvalid = true
	}

	for _, it := range cloned {
		if hasSendMeta {
			origin := sendMeta.origin
			targetID := sendMeta.targetID
			runID := sendMeta.runID
			if origin.SessionEpoch == 0 && sendMeta.epoch != 0 {
				origin.SessionEpoch = sendMeta.epoch
			}
			if it.Origin.Captured && it.Origin.ContextEpochCaptured {
				if it.Origin.MissingAtQueue {
					failClosedPrompts = append(failClosedPrompts, it.Prompt)
					continue
				}
				origin.FromQueuedOrigin = true
				origin.ContextEpochCaptured = true
				origin.DelEpoch = it.Origin.DelEpoch
				origin.BackendGen = it.Origin.BackendGen
				if it.Origin.SessionEpoch != 0 {
					origin.SessionEpoch = it.Origin.SessionEpoch
				}
				if bid := strings.TrimSpace(it.Origin.BackendID); bid != "" {
					origin.BackendID = bid
				}
				if it.Origin.BackendKind != "" {
					origin.BackendKind = it.Origin.BackendKind
				}
				if it.Origin.BackendInst != nil {
					origin.BackendInst = it.Origin.BackendInst
					origin.HasBackendInst = true
				}
				origin.Model = strings.TrimSpace(it.Origin.Model)
				origin.ContextEpoch = it.Origin.ContextEpoch
				origin.ScopeRoot = it.Origin.ScopeRoot
				origin.FollowActiveFile = it.Origin.FollowActiveFile
				origin.HasScopeEpoch = true
				origin.ScopeEpoch = it.Origin.ScopeEpoch
				if it.Origin.Scope.Captured {
					origin.Scope = it.Origin.Scope.Clone()
				}
				if wd := rawWorkspacePath(it.Origin.Workdir); wd != "" {
					origin.Workdir = wd
				}
				if tid := strings.TrimSpace(it.Origin.TargetID); tid != "" && targetID == "" {
					targetID = tid
				}
			}
			recs = append(recs, RecoveredComposerItem{
				Item:     it.Prompt,
				Origin:   origin,
				TargetID: targetID,
				RunID:    runID,
			})
			continue
		}

		// Structured item without sendMeta (e.g. aborted reserved steered follow-up):
		// strictly preserve its frozen QueuedItemOrigin; NEVER reconstruct from current session.
		origin, tid, rid, ok := unsentPromptOriginFromQueuedItem(it, snapPtr, spec)
		if !ok {
			failClosedPrompts = append(failClosedPrompts, it.Prompt)
			continue
		}
		recs = append(recs, RecoveredComposerItem{
			Item:     it.Prompt,
			Origin:   origin,
			TargetID: tid,
			RunID:    rid,
		})
	}

	if len(failClosedPrompts) > 0 {
		a.ai.sessionsDirty.Store(true)
		if !a.winClosed.Load() && !mgr.IsClosed() {
			addPendingReconfirmEntriesIdempotent(mgr, sid, failClosedPrompts...)
		}
	}
	if len(recs) == 0 {
		if hasSendMeta {
			a.syncMu.Lock()
			if cur, ok := a.ai.asyncSendOrigins[sid]; ok && cur.sendSeq == sendMeta.sendSeq {
				delete(a.ai.asyncSendOrigins, sid)
			}
			a.syncMu.Unlock()
		}
		return
	}

	allPrompts := func(list []RecoveredComposerItem) []ai.QueuedPrompt {
		out := make([]ai.QueuedPrompt, len(list))
		for i, r := range list {
			out[i] = r.Item
		}
		return out
	}

	a.winMu.RLock()
	hasUIPump := a.win != nil || a.testPostUIHook != nil
	a.winMu.RUnlock()
	if !hasUIPump {
		if hasSendMeta {
			a.syncMu.Lock()
			if cur, ok := a.ai.asyncSendOrigins[sid]; ok && cur.sendSeq == sendMeta.sendSeq {
				delete(a.ai.asyncSendOrigins, sid)
			}
			a.syncMu.Unlock()
		}
		a.ai.sessionsDirty.Store(true)
		if !a.winClosed.Load() && !mgr.IsClosed() && a.ai.mgrAtomic.Load() == mgr {
			addPendingReconfirmEntriesIdempotent(mgr, sid, allPrompts(recs)...)
		}
		return
	}
	a.postUI(func() {
		a.ai.sessionsDirty.Store(true)
		if hasSendMeta {
			a.syncMu.Lock()
			if cur, ok := a.ai.asyncSendOrigins[sid]; ok && cur.sendSeq == sendMeta.sendSeq {
				if cur.composerRev != 0 {
					sendMeta.composerRev = cur.composerRev
				}
				delete(a.ai.asyncSendOrigins, sid)
			}
			a.syncMu.Unlock()
		}
		if a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
			if !mgr.IsClosed() && !a.winClosed.Load() {
				addPendingReconfirmEntriesIdempotent(mgr, sid, allPrompts(recs)...)
			}
			return
		}
		staleSendSeq := false
		if hasSendMeta && sendMeta.sendSeq != 0 {
			a.syncMu.Lock()
			if curSeq := a.ai.asyncSendSeq[sid]; curSeq != sendMeta.sendSeq {
				staleSendSeq = true
			}
			a.syncMu.Unlock()
		}
		execIdentityInvalid := identityInvalid
		if hasSendMeta && sendMeta.epoch != 0 && mgr.SessionEpoch(sid) != sendMeta.epoch {
			execIdentityInvalid = true
		}
		sameSession := strings.TrimSpace(a.ai.activeID) == sid
		curKey := a.currentComposerSessionKey(sid)
		if hasSendMeta && sendMeta.sessionKey.SessionID != "" &&
			(sendMeta.sessionKey.SessionID != curKey.SessionID ||
				(sendMeta.sessionKey.ManagerSeq != 0 && sendMeta.sessionKey.ManagerSeq != curKey.ManagerSeq) ||
				(sendMeta.sessionKey.SessionEpoch != 0 && sendMeta.sessionKey.SessionEpoch != curKey.SessionEpoch)) {
			execIdentityInvalid = true
		}
		var doc *ComposerDocument
		if sameSession {
			doc = a.syncComposerDocFromFields(sid, nil)
		}
		newerManualEdit := hasSendMeta && sendMeta.composerRev != 0 && doc != nil && doc.Revision > sendMeta.composerRev
		composerOccupied := sameSession && (strings.TrimSpace(a.ai.input) != "" || len(a.ai.attachments) > 0)

		var filtered []RecoveredComposerItem
		for _, r := range recs {
			if r.Item.ID != "" && doc != nil && doc.HasQueueID(r.Item.ID) {
				continue
			}
			filtered = append(filtered, r)
		}
		if len(filtered) == 0 {
			return
		}
		if staleSendSeq || composerOccupied || execIdentityInvalid || newerManualEdit {
			addPendingReconfirmEntriesIdempotent(mgr, sid, allPrompts(filtered)...)
			return
		}
		a.recoverUnsentRecoveredItemsForSession(mgr, sid, filtered, execIdentityInvalid)
	})
}

func (a *App) handleAsyncPreBackendCancel(mgr *ai.Manager, sessionID, prompt string, attachments []ai.ContextAttachment, cancelErr error) {
	if a == nil || mgr == nil || a.winClosed.Load() || mgr.IsClosed() {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" || (strings.TrimSpace(prompt) == "" && len(attachments) == 0) {
		return
	}
	item := ai.QueuedPrompt{
		Text:        prompt,
		Attachments: slices.Clone(attachments),
		QueuedAt:    time.Now(),
	}

	var (
		hasOrigin bool
		sendMeta  asyncSendOrigin
	)
	a.syncMu.Lock()
	if a.ai.asyncSendOrigins != nil {
		if entry, ok := a.ai.asyncSendOrigins[sid]; ok && entry.mgr == mgr && entry.prompt == prompt {
			sendMeta = entry
			hasOrigin = true
			delete(a.ai.asyncSendOrigins, sid)
		}
	}
	a.syncMu.Unlock()

	targetID := ""
	runID := ""
	var origin unsentPromptOrigin
	identityInvalid := false
	if hasOrigin {
		targetID = sendMeta.targetID
		runID = sendMeta.runID
		origin = sendMeta.origin
		if origin.SessionEpoch == 0 && sendMeta.epoch != 0 {
			origin.SessionEpoch = sendMeta.epoch
		}
		if sendMeta.epoch != 0 && mgr.SessionEpoch(sid) != sendMeta.epoch {
			identityInvalid = true
		}
	} else if snap, ok := mgr.SessionSnapshot(sid); ok {
		spec := a.linkedTargetForSession(snap)
		origin = captureUnsentPromptOriginWithMgr(mgr, snap, spec)
		if spec != nil {
			targetID = strings.TrimSpace(spec.TargetID)
			runID = strings.TrimSpace(spec.RunID)
		} else {
			targetID = strings.TrimSpace(snap.TargetID)
		}
	}

	a.winMu.RLock()
	hasUIPump := a.win != nil || a.testPostUIHook != nil
	a.winMu.RUnlock()
	if !hasUIPump {
		a.ai.sessionsDirty.Store(true)
		if !a.winClosed.Load() && !mgr.IsClosed() && a.ai.mgrAtomic.Load() == mgr {
			mgr.AddPendingReconfirmEntries(sid, item)
		}
		return
	}
	a.postUI(func() {
		a.ai.sessionsDirty.Store(true)
		if a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr {
			if !mgr.IsClosed() && !a.winClosed.Load() {
				addPendingReconfirmEntriesIdempotent(mgr, sid, item)
			}
			return
		}
		staleSendSeq := false
		if hasOrigin && sendMeta.sendSeq != 0 {
			a.syncMu.Lock()
			if curSeq := a.ai.asyncSendSeq[sid]; curSeq != sendMeta.sendSeq {
				staleSendSeq = true
			}
			a.syncMu.Unlock()
		}
		execIdentityInvalid := identityInvalid
		if hasOrigin && sendMeta.epoch != 0 && mgr.SessionEpoch(sid) != sendMeta.epoch {
			execIdentityInvalid = true
		}
		sameSession := strings.TrimSpace(a.ai.activeID) == sid
		curKey := a.currentComposerSessionKey(sid)
		if hasOrigin && sendMeta.sessionKey.SessionID != "" &&
			(sendMeta.sessionKey.SessionID != curKey.SessionID ||
				(sendMeta.sessionKey.ManagerSeq != 0 && sendMeta.sessionKey.ManagerSeq != curKey.ManagerSeq) ||
				(sendMeta.sessionKey.SessionEpoch != 0 && sendMeta.sessionKey.SessionEpoch != curKey.SessionEpoch)) {
			execIdentityInvalid = true
		}
		var doc *ComposerDocument
		if sameSession {
			doc = a.syncComposerDocFromFields(sid, nil)
		}
		newerManualEdit := hasOrigin && sendMeta.composerRev != 0 && doc != nil && doc.Revision > sendMeta.composerRev
		duplicateQueueID := item.ID != "" && doc != nil && doc.HasQueueID(item.ID)
		composerOccupied := sameSession && (strings.TrimSpace(a.ai.input) != "" || len(a.ai.attachments) > 0)
		if staleSendSeq || composerOccupied || execIdentityInvalid || newerManualEdit || duplicateQueueID {
			if !duplicateQueueID {
				addPendingReconfirmEntriesIdempotent(mgr, sid, item)
			}
			return
		}
		a.recoverUnsentPromptForSessionWithOrigin(mgr, sid, targetID, runID, origin, []ai.QueuedPrompt{item}, execIdentityInvalid)
	})
}

func (a *App) evaluateAISessionSendGuard(snap ai.Session) aiSessionSendGuard {
	spec := a.linkedTargetForSession(snap)

	effectiveDir := rawWorkspacePath(snap.BoundWorkdir)
	if effectiveDir == "" && spec != nil && !isEmptyWorkspacePath(spec.Workdir) {
		effectiveDir = rawWorkspacePath(spec.Workdir)
	}
	if effectiveDir == "" {
		effectiveDir = rawWorkspacePath(snap.WorkspaceRoot)
	}
	if effectiveDir == "" && a.eng != nil {
		effectiveDir = rawWorkspacePath(a.eng.RootDir())
	}

	effectiveRepo := ""
	if spec != nil && !isEmptyWorkspacePath(spec.RepoCanonicalID) {
		effectiveRepo = rawWorkspacePath(spec.RepoCanonicalID)
	} else if !isEmptyWorkspacePath(snap.BoundRepoRoot) {
		effectiveRepo = rawWorkspacePath(snap.BoundRepoRoot)
	} else if !isEmptyWorkspacePath(snap.WorkspaceRoot) {
		effectiveRepo = rawWorkspacePath(snap.WorkspaceRoot)
	} else {
		effectiveRepo = effectiveDir
	}

	g := aiSessionSendGuard{
		targetSpec:    spec,
		effectiveRepo: effectiveRepo,
		effectiveDir:  effectiveDir,
	}

	hub := a.appHub()
	winID := a.windowID()

	// 1. Multi-window Ownership (AccessReadOnlyPreview)
	if (effectiveRepo != "" && hub.EffectiveReviewAccess(hubAccessRootKey(effectiveRepo), winID) == ai.AccessReadOnlyPreview) ||
		(effectiveDir != "" && !sameRawWorkspaceDir(effectiveDir, effectiveRepo) && hub.EffectiveReviewAccess(hubAccessRootKey(effectiveDir), winID) == ai.AccessReadOnlyPreview) {
		g.blocked = true
		g.toastTitle = a.tr("只读预览模式", "Read-Only Preview")
		g.toastMsg = a.tr("当前仓库已由其他窗口接管，只读预览不可发送修改指令，请前往所属窗口操作", "This repository is managed by another window; sending is disabled in read-only preview. Switch to the owning window.")
		g.toastTone = "warning"
		g.readOnlyStrip = a.tr("只读历史 / 所属窗口已打开该仓库 · 不可直接发送", "Read-only history / repository open in owning window · sending disabled")
		return g
	}

	// 2a. Missing / Removed Linked Target
	if strings.TrimSpace(snap.TargetID) != "" && spec == nil {
		g.blocked = true
		g.toastTitle = a.tr("目标不存在（仅浏览历史）", "Target Missing (History Only)")
		g.toastMsg = a.tr("关联的任务目标已移除或不存在，已锁定为只读历史", "Linked target was removed or no longer exists; locked to read-only history.")
		g.toastTone = "warning"
		g.readOnlyStrip = a.tr("只读历史 / 关联目标已不存在 · 不可直接发送", "Read-only history / linked target missing · sending disabled")
		return g
	}

	// 2b. Worktree / Target Initializing Phase (ExecStarting) or Stopping Drain (ExecStopping)
	if spec != nil && spec.ExecState == ai.ExecStarting {
		g.blocked = true
		g.toastTitle = a.tr("工作树正在初始化", "Worktree Initializing")
		g.toastMsg = a.tr("工作树正在初始化，请稍候", "Worktree is initializing, please wait.")
		g.toastTone = "info"
		g.readOnlyStrip = a.tr("工作树正在初始化，请稍候 · 暂不可直接发送", "Worktree initializing, please wait · sending paused")
		return g
	}
	if spec != nil && spec.ExecState == ai.ExecStopping {
		g.blocked = true
		g.toastTitle = a.tr("任务正在停止", "Task Stopping")
		g.toastMsg = a.tr("当前任务正在停止中，请等待完全退出后再发送", "Current task is still stopping; wait until it fully exits before sending.")
		g.toastTone = "info"
		g.readOnlyStrip = a.tr("任务正在停止中，请稍候 · 暂不可直接发送", "Task stopping, please wait · sending paused")
		return g
	}

	// 2c. Target Availability & Cleanup / Land State
	if spec != nil {
		unavail := spec.Availability != "" && spec.Availability != ai.AvailAvailable
		cleaned := spec.CleanupState != "" && spec.CleanupState != ai.CleanupNone
		landed := spec.LandState != "" && spec.LandState != ai.LandNone
		if unavail || cleaned || landed {
			g.blocked = true
			g.toastTitle = a.tr("目标不可用（仅浏览历史）", "Target Unavailable (History Only)")
			g.toastMsg = a.tr("目标工作树或工作区已失效或已清理，仅允许浏览历史记录", "Target worktree or workspace is unavailable or cleaned; history-only viewing is allowed.")
			g.toastTone = "warning"
			g.readOnlyStrip = a.tr("只读历史 / 目标工作树已失效或已清理 · 不可直接发送", "Read-only history / target worktree missing or cleaned · sending disabled")
			return g
		}
		if ai.HasPendingRebindTx(spec) {
			rebindDir := rawWorkspacePath(snap.BoundWorkdir)
			if rebindDir == "" {
				rebindDir = rawWorkspacePath(spec.Workdir)
			}
			if rebindDir == "" {
				rebindDir = rawWorkspacePath(snap.WorkspaceRoot)
			}
			g.blocked = true
			g.canRebindWorktree = true
			g.rebindSummary, g.rebindGitDir, g.rebindBranch, g.rebindInstanceID, g.rebindHasBranch = a.buildWorktreeRebindInfo(snap, spec, rebindDir)
			g.toastTitle = a.tr("工作树重绑未完成（仅只读查看）", "Worktree Rebind Pending (Read-Only)")
			g.toastMsg = a.tr("工作树重绑尚未完成提交，当前仅可只读查看", "Worktree rebind has not finished committing; read-only viewing only.")
			g.toastTone = "warning"
			g.readOnlyStrip = a.tr("只读历史 / 工作树重绑尚未完成提交，当前仅可只读查看", "Read-only history / worktree rebind has not finished committing; read-only viewing only")
			return g
		}
	}

	// 3. Directory Existence on Disk
	checkDir := rawWorkspacePath(snap.BoundWorkdir)
	if checkDir == "" && spec != nil && !isEmptyWorkspacePath(spec.Workdir) {
		checkDir = rawWorkspacePath(spec.Workdir)
	}
	if checkDir == "" {
		checkDir = rawWorkspacePath(snap.WorkspaceRoot)
	}
	if checkDir != "" {
		if info, err := os.Stat(checkDir); err != nil || !info.IsDir() {
			g.blocked = true
			g.toastTitle = a.tr("目标工作目录不存在", "Target Directory Missing")
			g.toastMsg = a.tr("目标工作目录已不存在，仅允许浏览历史记录", "Target working directory no longer exists; history-only viewing is permitted.")
			g.toastTone = "warning"
			g.readOnlyStrip = a.tr("只读历史 / 原工作目录已不存在 · 不可直接发送", "Read-only history / original directory missing · sending disabled")
			return g
		}
	}

	// 3b. Worktree Instance Verification (blocks legacy unstamped, Session/Hub unsynced, moved/swapped/forged/recreated/branch-switched worktrees)
	if spec != nil && spec.Location == ai.LocationWorktree {
		if spec.WorktreeDetached != snap.BoundWorktreeDetached {
			g.blocked = true
			g.canRebindWorktree = true
			g.rebindSummary, g.rebindGitDir, g.rebindBranch, g.rebindInstanceID, g.rebindHasBranch = a.buildWorktreeRebindInfo(snap, spec, checkDir)
			g.toastTitle = a.tr("工作树分支状态未同步（仅浏览历史）", "Worktree Branch State Out of Sync (History Only)")
			g.toastMsg = a.tr("会话与目标的工作树分支状态未同步，请重新确认重绑", "Session and target worktree branch state are out of sync; confirm to rebind.")
			g.toastTone = "warning"
			g.readOnlyStrip = a.tr("只读历史 / 会话与目标的工作树分支状态未同步，请重新确认重绑", "Read-only history / session and target worktree branch state out of sync; confirm to rebind")
			return g
		}
		hubInst := strings.TrimSpace(spec.WorktreeInstanceID)
		sessInst := strings.TrimSpace(snap.BoundWorktreeInstanceID)
		hubDir := rawWorkspacePath(spec.Workdir)
		sessDir := rawWorkspacePath(snap.BoundWorkdir)
		hubBranch := strings.TrimSpace(spec.Branch)
		sessBranch := strings.TrimSpace(snap.BoundWorktreeBranch)
		hubGitDir := rawWorkspacePath(spec.WorktreeGitDir)
		sessGitDir := rawWorkspacePath(snap.BoundWorktreeGitDir)
		hubLegacy := ai.IsLegacyUnstampedWorktreeTarget(spec)
		hubUnsynced := (sessInst != "" && hubInst != sessInst) ||
			(hubDir != "" && sessDir != "" && !sameRawWorkspaceDir(hubDir, sessDir)) ||
			(hubBranch != "" && sessBranch != "" && hubBranch != sessBranch) ||
			(hubGitDir != "" && sessGitDir != "" && !sameRawWorkspaceDir(hubGitDir, sessGitDir))
		if hubLegacy || hubUnsynced {
			g.blocked = true
			g.canRebindWorktree = true
			g.rebindSummary, g.rebindGitDir, g.rebindBranch, g.rebindInstanceID, g.rebindHasBranch = a.buildWorktreeRebindInfo(snap, spec, checkDir)
			if hubUnsynced {
				g.toastTitle = a.tr("工作树绑定未同步（仅浏览历史）", "Worktree Binding Out of Sync (History Only)")
				g.toastMsg = a.tr("会话与目标的工作树绑定状态未同步，请重新确认重绑", "Session and target worktree bindings are out of sync; confirm to rebind.")
				g.toastTone = "warning"
				g.readOnlyStrip = a.tr("只读历史 / 会话与目标的工作树绑定状态未同步，请重新确认重绑", "Read-only history / session and target worktree bindings out of sync; confirm to rebind")
			} else {
				g.toastTitle = a.tr("工作树缺少实例标识（仅浏览历史）", "Worktree Missing Instance ID (History Only)")
				g.toastMsg = a.tr("会话与目标的工作树绑定状态未同步，请重新确认重绑", "Session and target worktree bindings are out of sync; confirm to rebind.")
				g.toastTone = "warning"
				g.readOnlyStrip = a.tr("只读历史 / 会话与目标的工作树绑定状态未同步，请重新确认重绑", "Read-only history / session and target worktree bindings out of sync; confirm to rebind")
			}
			return g
		}
	}
	if ai.IsLegacyUnstampedWorktreeSession(&snap) {
		g.blocked = true
		g.canRebindWorktree = true
		g.rebindSummary, g.rebindGitDir, g.rebindBranch, g.rebindInstanceID, g.rebindHasBranch = a.buildWorktreeRebindInfo(snap, spec, checkDir)
		g.toastTitle = a.tr("工作树缺少实例标识（仅浏览历史）", "Worktree Missing Instance ID (History Only)")
		g.toastMsg = a.tr("历史工作树会话缺少实例标识，默认只读，请确认后重新绑定", "Legacy worktree session lacks an instance ID; read-only by default until confirmed and rebound.")
		g.toastTone = "warning"
		g.readOnlyStrip = a.tr("只读历史 / 历史工作树会话缺少实例标识，默认只读，请确认后重新绑定", "Read-only history / legacy worktree session lacks instance ID; confirm to rebind")
		return g
	}
	isBoundWorktree := snap.BoundIsWorktree ||
		snap.BoundWorktreeDetached ||
		!isEmptyWorkspacePath(snap.BoundWorktreeGitDir) ||
		strings.TrimSpace(snap.BoundWorktreeInstanceID) != "" ||
		strings.TrimSpace(snap.BoundWorktreeBranch) != "" ||
		(spec != nil && spec.Location == ai.LocationWorktree)
	if isBoundWorktree {
		expectedGitDir := rawWorkspacePath(snap.BoundWorktreeGitDir)
		if expectedGitDir == "" && spec != nil {
			expectedGitDir = rawWorkspacePath(spec.WorktreeGitDir)
		}
		expectedInstID := strings.TrimSpace(snap.BoundWorktreeInstanceID)
		if expectedInstID == "" && spec != nil {
			expectedInstID = strings.TrimSpace(spec.WorktreeInstanceID)
		}
		expectDetached := snap.BoundWorktreeDetached || (spec != nil && spec.WorktreeDetached)
		expectedBranch := strings.TrimSpace(snap.BoundWorktreeBranch)
		if expectedBranch == "" && !expectDetached && spec != nil {
			expectedBranch = strings.TrimSpace(spec.Branch)
		}
		if _, _, _, idErr := ai.VerifyWorktreeInstanceFull(checkDir, effectiveRepo, expectedGitDir, expectedInstID, expectedBranch, expectDetached); idErr != nil {
			g.blocked = true
			g.canRebindWorktree = true
			g.rebindSummary, g.rebindGitDir, g.rebindBranch, g.rebindInstanceID, g.rebindHasBranch = a.buildWorktreeRebindInfo(snap, spec, checkDir)
			g.toastTitle = a.tr("工作树身份不匹配（仅浏览历史）", "Worktree Identity Mismatch (History Only)")
			g.toastMsg = a.tr("原工作树已被移除、重建或切换分支（身份不匹配），已锁定为只读历史", "Original worktree was removed, recreated, or switched branches (identity mismatch); locked to read-only history.")
			g.toastTone = "warning"
			g.readOnlyStrip = a.tr("只读历史 / 原工作树已被移除、重建或切换分支 · 不可直接发送", "Read-only history / original worktree removed, recreated, or branch changed · sending disabled")
			return g
		}
	}

	// 4. Live FIFO Queued State
	if spec != nil && spec.ExecState == ai.ExecQueued {
		g.blocked = true
		g.toastTitle = a.tr("任务排队中", "Task Queued")
		g.toastMsg = a.tr("该 Live 写任务正在排队等待独占写锁", "This Live write task is queued waiting for the exclusive write lock.")
		g.toastTone = "info"
		g.readOnlyStrip = a.tr("该 Live 写任务正在排队等待独占写锁 · 暂不可直接发送", "Live write task queued for exclusive write lock · sending paused")
		return g
	}

	// 4b. Read-Only Contract Enforcement (never allow mutating a read-only target/session to writable)
	contractReadOnly := snap.ForceReadOnly || (spec != nil && spec.Permission == ai.PermReadOnly)
	sessionWantsWrite := !(snap.Mode == ai.ModeAsk || snap.Mode == ai.ModePlan || snap.Approval == ai.ApprovalReadOnly)
	if contractReadOnly && sessionWantsWrite {
		g.blocked = true
		g.toastTitle = a.tr("只读目标不可写入", "Read-Only Target Locked")
		g.toastMsg = a.tr("只读目标不可直接切换为可写模式，请新建可写任务", "Read-only targets cannot be switched to writable mode; please start a new writable task.")
		g.toastTone = "warning"
		g.readOnlyStrip = a.tr("只读目标不可直接切换为可写模式 · 请新建可写任务", "Read-only target cannot switch to writable mode · start a new writable task")
		return g
	}

	// 4c. Multi-Root Scope Ownership & Managed Target Root Confinement
	isReadOnly := !sessionWantsWrite
	if !isReadOnly && hub != nil {
		if scopeErr := a.checkWritableScopeAndRoots(hub, winID, spec, snap, false, ai.TurnStartAdmission{}, effectiveDir); scopeErr != nil {
			reason, _ := isPreBackendRejectError(scopeErr)
			g.blocked = true
			g.toastTone = "warning"
			if reason == "window_ownership_lost" {
				g.toastTitle = a.tr("只读预览模式", "Read-Only Preview")
				g.toastMsg = a.tr("所选项目已由其他窗口接管，只读预览不可发送修改指令，请前往所属窗口操作", "The selected project is managed by another window; sending is disabled in read-only preview. Switch to the owning window.")
				g.readOnlyStrip = a.tr("只读历史 / 所选项目已由其他窗口接管 · 不可直接发送", "Read-only history / selected project owned by another window · sending disabled")
			} else {
				g.toastTitle = a.tr("任务范围不匹配", "Task Scope Mismatch")
				g.toastMsg = a.launchIneligibleMessage("scope_root_mismatch")
				g.readOnlyStrip = a.tr("任务范围不匹配 / 所选项目与绑定任务仓库不同 · 请切换范围或新建任务", "Scope mismatch / selected project differs from bound task repo · switch scope or start a new task")
			}
			return g
		}
	}

	// 5. Live Write Exclusivity on Regular Chat Writes (P1-13)
	isWorktree := isBoundWorktree ||
		(!isEmptyWorkspacePath(snap.BoundWorkdir) && !isEmptyWorkspacePath(snap.BoundRepoRoot) && !sameRawWorkspaceDir(snap.BoundWorkdir, snap.BoundRepoRoot)) ||
		(!isEmptyWorkspacePath(snap.BoundWorkdir) && !a.workspaceHasRoot(snap.BoundWorkdir))
	if !isReadOnly && !isWorktree && effectiveDir != "" {
		selfTargetID := strings.TrimSpace(snap.TargetID)
		if selfTargetID == "" && spec != nil {
			selfTargetID = strings.TrimSpace(spec.TargetID)
		}
		if holder := hub.Scheduler().HolderEntry(hubAccessRootKey(effectiveDir)); holder != nil && holder.TargetID != "" &&
			holder.TargetID != selfTargetID && holder.SessionID != snap.ID {
			g.blocked = true
			g.toastTitle = a.tr("工作区写锁被占用", "Workspace Write Lock Held")
			g.toastMsg = a.tr("当前工作区已有另一个 Live 写任务持有独占写锁，请等待其完成或切换为只读/Worktree 模式", "Another Live write task holds the exclusive write lock for this workspace; wait for it to finish or switch to read-only/worktree mode.")
			g.toastTone = "warning"
			g.readOnlyStrip = a.tr("工作区正由其他 Live 写任务独占 · 暂不可直接写入", "Workspace write lock held by another Live task · writes paused")
			return g
		}
	}

	return g
}

func preserveRawWorkspaceAlias(eng *engine.Engine, dir string) string {
	raw := rawWorkspacePath(dir)
	if raw == "" || eng == nil {
		return raw
	}
	canon := canonicalRawWorkspaceKey(raw)
	if canon == "" || raw != canon {
		return raw
	}
	if engRoot := rawWorkspacePath(eng.RootDir()); engRoot != "" && sameRawWorkspaceDir(engRoot, raw) && engRoot != canonicalRawWorkspaceKey(engRoot) {
		return engRoot
	}
	for _, rt := range eng.WorkspaceRoots() {
		if cand := rawWorkspacePath(rt.Dir); cand != "" && sameRawWorkspaceDir(cand, raw) && cand != canonicalRawWorkspaceKey(cand) {
			return cand
		}
	}
	return raw
}

func (a *App) sendRawAIPrompt(sess *ai.Session, prompt string) {
	a.sendRawAIPromptFromSnapshot(sess, prompt, nil)
}

func (a *App) sendRawAIPromptFromSnapshot(sess *ai.Session, prompt string, snapDoc *ComposerSendSnapshot) {
	if a.ai.mgr == nil || sess == nil || a.ai.filePick != nil {
		return
	}
	fromActiveComposer := strings.TrimSpace(a.ai.activeID) == strings.TrimSpace(sess.ID)
	if fromActiveComposer {
		if snapDoc != nil {
			// Re-verify document revision and route did not drift since snapshot capture.
			a.reconcileRecoveredComposerForSession(sess.ID)
			curDoc := a.syncComposerDocFromFields(sess.ID, nil)
			curKey := a.currentComposerSessionKey(sess.ID)
			if curDoc == nil || curDoc.Revision != snapDoc.Revision || curDoc.HasDriftedAmbiguity() ||
				(snapDoc.SessionKey.SessionID != "" && snapDoc.SessionKey != curKey) {
				msg := a.tr("草稿内容或会话路由已发生变化，已中止本次发送并保留输入框内容", "Composer draft or session route changed; aborted send and preserved input.")
				a.statusMsg = msg
				a.notifyToast(a.tr("发送已中止", "Send Aborted"), msg, "warning")
				return
			}
		} else {
			beforeInput := a.ai.input
			a.reconcileRecoveredComposerForSession(sess.ID)
			if curDoc := a.syncComposerDocFromFields(sess.ID, nil); curDoc != nil && curDoc.HasDriftedAmbiguity() &&
				(prompt == beforeInput || strings.TrimSpace(prompt) == strings.TrimSpace(beforeInput)) {
				msg := a.tr("输入框中存在与待确认旧指令同文的歧义内容，请先确认或丢弃待确认项后再发送（已保留草稿）", "Composer contains text ambiguous with a pending re-confirmation item; confirm or discard the pending item before sending (draft preserved).")
				a.statusMsg = msg
				a.notifyToast(a.tr("需要确认草稿来源", "Confirm Draft Provenance"), msg, "warning")
				return
			}
			if a.ai.input != beforeInput && prompt == beforeInput {
				prompt = a.ai.input
			}
		}
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return
	}
	var attachSource []ai.ContextAttachment
	if snapDoc != nil {
		attachSource = slices.Clone(snapDoc.Attachments)
	} else {
		attachSource = slices.Clone(a.ai.attachments)
	}
	capturedSessEpoch := a.ai.mgr.SessionEpoch(sess.ID)
	snap, _, _, ok := a.ai.mgr.SnapshotSession(sess.ID)
	if !ok {
		snap = *sess
	}
	guard := a.evaluateAISessionSendGuard(snap)
	if guard.blocked {
		a.statusMsg = guard.toastMsg
		a.notifyToast(guard.toastTitle, guard.toastMsg, guard.toastTone)
		return
	}
	if snap.ScopeRoot != "" && !snap.FollowActiveFile &&
		!(snap.WorkspaceRoot != "" && sameRawWorkspaceDir(snap.ScopeRoot, snap.WorkspaceRoot)) &&
		!(snap.BoundWorkdir != "" && sameRawWorkspaceDir(snap.ScopeRoot, snap.BoundWorkdir)) &&
		a.eng != nil && !slices.ContainsFunc(a.eng.WorkspaceRoots(), func(root engine.WorkspaceRoot) bool { return root.Name == snap.ScopeRoot }) {
		a.statusMsg = fmt.Sprintf(a.tr("项目 %s 已从工作区移除，请重新选择 AI 范围。", "Project %s was removed. Select a new AI scope."), snap.ScopeRoot)
		a.notifyToast(a.tr("AI 范围已失效", "AI scope unavailable"), a.statusMsg, "warning")
		return
	}
	preserveComposerOnSyncAbort := func(err error) {
		a.notifySessionUpdateError(err)
		if a.ai.activeID == snap.ID || strings.TrimSpace(a.ai.activeID) == "" {
			if a.ai.input == "" {
				a.setComposerTextProgrammatic(prompt, ComposerEditProgram)
			}
		}
	}
	// Preserve BoundWorkdir (and backfill from linked worktree target if needed) without ever overwriting to primary root.
	if guard.targetSpec != nil && guard.targetSpec.Location == ai.LocationWorktree &&
		!isEmptyWorkspacePath(guard.targetSpec.Workdir) &&
		(isEmptyWorkspacePath(snap.BoundWorkdir) ||
			strings.TrimSpace(snap.BoundWorktreeInstanceID) == "" ||
			(!snap.BoundWorktreeDetached && !guard.targetSpec.WorktreeDetached && strings.TrimSpace(snap.BoundWorktreeBranch) == "")) {
		boundWD := safeCleanWorkspacePath(guard.targetSpec.Workdir)
		boundRepo := rawWorkspacePath(guard.targetSpec.RepoCanonicalID)
		targetID := strings.TrimSpace(guard.targetSpec.TargetID)
		boundGitDir := rawWorkspacePath(guard.targetSpec.WorktreeGitDir)
		boundInstID := strings.TrimSpace(guard.targetSpec.WorktreeInstanceID)
		boundBranch := strings.TrimSpace(guard.targetSpec.Branch)
		boundDetached := guard.targetSpec.WorktreeDetached
		if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) {
			if isEmptyWorkspacePath(s.BoundWorkdir) {
				s.BoundWorkdir = boundWD
			}
			if isEmptyWorkspacePath(s.BoundRepoRoot) && boundRepo != "" {
				s.BoundRepoRoot = boundRepo
			}
			if strings.TrimSpace(s.TargetID) == "" && targetID != "" {
				s.TargetID = targetID
			}
			s.BoundIsWorktree = true
			if isEmptyWorkspacePath(s.BoundWorktreeGitDir) && boundGitDir != "" {
				s.BoundWorktreeGitDir = boundGitDir
			}
			if strings.TrimSpace(s.BoundWorktreeInstanceID) == "" && boundInstID != "" {
				s.BoundWorktreeInstanceID = boundInstID
			}
			if boundDetached {
				s.BoundWorktreeDetached = true
				s.BoundWorktreeBranch = ""
			} else if !s.BoundWorktreeDetached && strings.TrimSpace(s.BoundWorktreeBranch) == "" && boundBranch != "" {
				s.BoundWorktreeBranch = boundBranch
			}
		}); err != nil {
			preserveComposerOnSyncAbort(err)
			return
		}
		if refreshed, ok := a.ai.mgr.SessionSnapshot(snap.ID); ok {
			snap = refreshed
		}
	}
	// User explicitly submitted a manual prompt: clear manual-stop hold for future delegations.
	a.setParentManuallyStopped(snap.ID, false)
	// Block new sends while any Sticky Approval Card or AskUserQuestion Card (including snoozed) is unresolved.
	if a.ai.mgr.BlockingCount(snap.ID) > 0 {
		a.statusMsg = a.tr("请先处理 AI 面板中待确认的操作或问题", "Resolve pending AI approval or question first")
		return
	}
	if a.ai.mgr.IsRunningTask(snap.ID) {
		a.statusMsg = a.tr("这是运行中的定时任务，请在普通对话中发送。", "Open a regular conversation to send a message while this task runs.")
		return
	}
	// Reject follow-up submissions while an active turn is stopping (between
	// clicking Stop and the old backend exiting) so the user's draft and
	// attachments remain safely in the composer instead of stranding in queue.
	if a.ai.mgr.IsStopping(snap.ID) {
		msg := a.tr("当前任务正在停止中，请等待完全退出后再发送（已保留输入框内容）", "Current task is still stopping; wait until it exits before sending (composer draft preserved).")
		a.statusMsg = msg
		a.notifyToast(a.tr("任务正在停止", "Task Stopping"), msg, "info")
		return
	}

	spec := guard.targetSpec
	hub := a.appHub()
	isReadOnly := snap.ForceReadOnly || snap.Mode == ai.ModeAsk || snap.Mode == ai.ModePlan || snap.Approval == ai.ApprovalReadOnly ||
		(spec != nil && spec.Permission == ai.PermReadOnly)
	isManagedWritableTarget := spec != nil && !isReadOnly &&
		(spec.Location == ai.LocationLive || spec.Location == ai.LocationWorktree)

	// Keep FIFO ordering when earlier follow-ups are already buffered in livePendingFollowUps
	// (or while a writable delivery turn owns the lifecycle monitor).
	if isManagedWritableTarget {
		liveOrig := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, spec)
		if capturedSessEpoch != 0 {
			liveOrig.SessionEpoch = capturedSessEpoch
		}
		liveOrig.MissingAtQueue = liveOrig.BackendInst == nil
		a.syncMu.Lock()
		routeToPending := a.ai.liveLaunching != nil && a.ai.liveLaunching[spec.TargetID] &&
			(len(a.ai.livePendingFollowUps[spec.TargetID]) > 0 || (a.ai.liveDeliveryActive != nil && a.ai.liveDeliveryActive[spec.TargetID]))
		if routeToPending {
			attach := append([]ai.ContextAttachment(nil), attachSource...)
			a.enqueueLivePendingFollowUpLocked(spec.TargetID, prompt, attach, liveOrig)
			a.syncMu.Unlock()
			invalidateTargetVerificationCAS(hub, spec.TargetID)
			a.clearActiveComposerDoc(snap.ID, ComposerEditClear)
			a.ai.popover = ""
			a.statusMsg = a.tr("已加入当前对话，将在合适节点自动衔接（未打断执行）", "Added to conversation without interrupting")
			return
		}
		a.syncMu.Unlock()
	}

	if a.ai.mgr.QueueFollowUpForEpoch(snap.ID, capturedSessEpoch, prompt, attachSource...) {
		if spec != nil && !isReadOnly {
			invalidateTargetVerificationCAS(hub, spec.TargetID)
		}
		a.clearActiveComposerDoc(snap.ID, ComposerEditClear)
		a.ai.popover = ""
		a.statusMsg = a.tr("已加入当前对话，将在合适节点自动衔接（未打断执行）", "Added to conversation without interrupting")
		return
	}
	if a.ai.mgr.IsStopping(snap.ID) {
		msg := a.tr("当前任务正在停止中，请等待完全退出后再发送（已保留输入框内容）", "Current task is still stopping; wait until it exits before sending (composer draft preserved).")
		a.statusMsg = msg
		a.notifyToast(a.tr("任务正在停止", "Task Stopping"), msg, "info")
		return
	}

	// If a managed writable target is already launching or draining between turns,
	// buffer the follow-up with the session's current (possibly missing) backend
	// metadata BEFORE running the idle missing-backend fallback below so a missing
	// endpoint is never silently rewritten to a different default backend.
	if isManagedWritableTarget {
		liveOrig := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, spec)
		if capturedSessEpoch != 0 {
			liveOrig.SessionEpoch = capturedSessEpoch
		}
		liveOrig.MissingAtQueue = liveOrig.BackendInst == nil
		a.syncMu.Lock()
		if a.ai.liveLaunching != nil && a.ai.liveLaunching[spec.TargetID] {
			attach := append([]ai.ContextAttachment(nil), attachSource...)
			a.enqueueLivePendingFollowUpLocked(spec.TargetID, prompt, attach, liveOrig)
			a.syncMu.Unlock()
			invalidateTargetVerificationCAS(hub, spec.TargetID)
			a.clearActiveComposerDoc(snap.ID, ComposerEditClear)
			a.ai.popover = ""
			a.statusMsg = a.tr("已加入当前对话，将在合适节点自动衔接（未打断执行）", "Added to conversation without interrupting")
			return
		}
		a.syncMu.Unlock()
	}

	// Ensure backend is registered; fall back gracefully if user deleted a preset.
	backendID := snap.BackendID
	if a.ai.mgr.Backend(backendID) == nil {
		bID, bKind, model := a.defaultAIBackendAndModel()
		backendID = bID
		if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) {
			s.BackendID = bID
			s.BackendKind = bKind
			if s.Model == "" {
				s.Model = model
			}
		}); err != nil {
			preserveComposerOnSyncAbort(err)
			return
		}
		if refreshed, ok := a.ai.mgr.SessionSnapshot(snap.ID); ok {
			snap = refreshed
		}
	}

	if snap.Approval == "" {
		pol := a.defaultAIApproval()
		if err := a.backfillLegacyEmptyApproval(a.ai.mgr, snap.ID, pol); err != nil {
			preserveComposerOnSyncAbort(err)
			return
		}
		if refreshed, ok := a.ai.mgr.SessionSnapshot(snap.ID); ok {
			snap = refreshed
		}
	}
	initialBackendInst := a.ai.mgr.Backend(backendID)

	attach := append([]ai.ContextAttachment(nil), attachSource...)

	// Unified execution lifecycle for writable Live and Worktree TargetSpecs:
	// - Serializes consecutive resume calls during the pre-rt.Running launch window
	// - Acquires exclusive LiveWriteScheduler ownership for Live targets
	// - Rotates RunID, sets ExecRunning, and invalidates verification atomically
	// - Holds write lock and reflects ExecStopping on ErrTurnStillStopping until SessionExitChan closes
	if isManagedWritableTarget {
		targetID := spec.TargetID
		isLive := spec.Location == ai.LocationLive
		slotDir := ""
		if isLive {
			slotDir = canonicalRawWorkspaceKey(guard.effectiveDir)
			if slotDir == "" {
				slotDir = canonicalRawWorkspaceKey(spec.Workdir)
			}
			if slotDir == "" {
				slotDir = canonicalRawWorkspaceKey(spec.RepoCanonicalID)
			}
		}

		liveOrig := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, spec)
		if capturedSessEpoch != 0 {
			liveOrig.SessionEpoch = capturedSessEpoch
		}
		liveOrig.BackendID = strings.TrimSpace(backendID)
		liveOrig.BackendInst = initialBackendInst
		liveOrig.HasBackendInst = true
		liveOrig.MissingAtQueue = initialBackendInst == nil
		a.syncMu.Lock()
		if a.ai.liveLaunching != nil && a.ai.liveLaunching[targetID] {
			a.enqueueLivePendingFollowUpLocked(targetID, prompt, attach, liveOrig)
			a.syncMu.Unlock()
			invalidateTargetVerificationCAS(hub, targetID)
			a.clearActiveComposerDoc(snap.ID, ComposerEditClear)
			a.ai.popover = ""
			a.statusMsg = a.tr("已加入当前对话，将在合适节点自动衔接（未打断执行）", "Added to conversation without interrupting")
			return
		}
		if a.ai.liveLaunching == nil {
			a.ai.liveLaunching = make(map[string]bool)
		}
		a.ai.liveLaunching[targetID] = true
		a.syncMu.Unlock()

		releaseLaunchOnAbort := func() {
			a.syncMu.Lock()
			delete(a.ai.liveLaunching, targetID)
			a.clearLivePendingFollowUpsLocked(targetID)
			a.syncMu.Unlock()
		}

		mgr := a.ai.mgr
		winID := a.windowID()
		nextRunID := ai.NewRunID()
		acquiredLiveLock := false
		var liveHandle *liveRunHandle
		if isLive && slotDir != "" {
			holder := hub.Scheduler().HolderEntry(slotDir)
			alreadyHolds := holder != nil && holder.TargetID == targetID
			if alreadyHolds && (spec.ExecState == ai.ExecRunning || spec.ExecState == ai.ExecStarting || spec.ExecState == ai.ExecStopping || (holder.RunID != "" && holder.RunID != nextRunID)) {
				releaseLaunchOnAbort()
				msg := a.tr("当前任务正在启动中，请稍候再发送", "Current task is still starting; please wait a moment.")
				a.statusMsg = msg
				a.notifyToast(a.tr("任务正在启动", "Task Starting"), msg, "info")
				return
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
				releaseLaunchOnAbort()
				msg := a.launchIneligibleMessage("live_physical_dir_drift")
				a.statusMsg = msg
				a.notifyToast(a.tr("Live 目录身份漂移", "Live Directory Identity Drift"), msg, "warning")
				return
			}
			slotKey, granted, _ := hub.Scheduler().AcquireOrQueueEntryKey(slotDir, ai.LiveWriteEntry{
				TargetID:      targetID,
				RunID:         nextRunID,
				SessionID:     snap.ID,
				Prompt:        prompt,
				OwnerWindowID: winID,
			})
			if !granted {
				hub.Scheduler().RemoveFromQueue(slotDir, targetID)
				releaseLaunchOnAbort()
				msg := a.tr("当前工作区已有另一个 Live 写任务持有独占写锁，请等待其完成或切换为只读/Worktree 模式", "Another Live write task holds the exclusive write lock for this workspace; wait for it to finish or switch to read-only/worktree mode.")
				a.statusMsg = msg
				a.notifyToast(a.tr("工作区写锁被占用", "Workspace Write Lock Held"), msg, "warning")
				return
			}
			if slotKey != "" {
				slotDir = slotKey
			}
			acquiredLiveLock = true
			liveHandle = reserveLiveRunHandle(slotDir, targetID, nextRunID, winID, mgr, snap.ID, nil)
			a.bindLivePhysicalDirIdentity(snap.ID, targetID, nextRunID, livePhysID)
		}

		wantWritable := !isReadOnly
		wtWorkdir := ""
		if !isLive {
			wtWorkdir = rawWorkspacePath(guard.effectiveDir)
			if wtWorkdir == "" {
				wtWorkdir = rawWorkspacePath(spec.Workdir)
			}
		}
		effWorkdir := guard.effectiveDir
		if !isLive && wtWorkdir != "" {
			effWorkdir = wtWorkdir
		}
		promptOrigin := captureUnsentPromptOriginWithMgr(mgr, snap, spec)
		if capturedSessEpoch != 0 {
			promptOrigin.SessionEpoch = capturedSessEpoch
		}
		// Atomically rotate RunID, invalidate verification, and mark ExecRunning.
		var rotateErr error
		for attempt := 0; attempt < 3; attempt++ {
			latest := hub.Target(targetID)
			if latest == nil {
				rotateErr = ai.ErrVersionConflict
				break
			}
			if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, latest, snap.ID, effWorkdir, wantWritable); !ok {
				rotateErr = errors.New(a.launchIneligibleMessage(reason))
				break
			}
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
				promptOrigin = captureUnsentPromptOriginWithMgr(mgr, snap, updated)
				if capturedSessEpoch != 0 {
					promptOrigin.SessionEpoch = capturedSessEpoch
				}
				break
			}
			if !errors.Is(rotateErr, ai.ErrVersionConflict) {
				break
			}
		}
		if rotateErr != nil {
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
			droppedPending, droppedMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
			a.syncMu.Unlock()
			if hasNext && nextEntry != nil {
				go dispatchWokenLiveWriteEntry(hub, a, slotDir, nextEntry)
			}
			if strings.TrimSpace(a.ai.activeID) == "" || strings.TrimSpace(a.ai.activeID) == strings.TrimSpace(snap.ID) {
				if strings.TrimSpace(a.ai.input) == "" && strings.TrimSpace(prompt) != "" {
					a.setComposerTextProgrammatic(prompt, ComposerEditProgram)
				}
				if len(a.ai.attachments) == 0 && len(attach) > 0 {
					a.replaceComposerAttachmentsProgrammatic(attach)
				}
			} else if strings.TrimSpace(prompt) != "" || len(attach) > 0 {
				a.recoverUnsentPromptForSessionWithOrigin(mgr, snap.ID, targetID, nextRunID, promptOrigin, []ai.QueuedPrompt{{
					Text:        prompt,
					Attachments: append([]ai.ContextAttachment(nil), attach...),
					QueuedAt:    time.Now(),
				}}, false)
			}
			if len(droppedPending) > 0 {
				eligDropped, staleDropped, _, _, _, _ := resolveManagedLiveFollowUps(mgr, snap.ID, droppedPending, droppedMeta, backendID)
				if len(staleDropped) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
					addPendingReconfirmEntriesIdempotent(mgr, snap.ID, staleDropped...)
				}
				if len(eligDropped) > 0 {
					recs := recoveredItemsFromManagedLiveFollowUps(eligDropped, droppedMeta, targetID, nextRunID, promptOrigin)
					a.recoverUnsentRecoveredItemsForSession(mgr, snap.ID, recs, false)
				}
			}
			a.notifyToast(a.tr("无法启动目标任务", "Could Not Start Target Task"), rotateErr.Error(), "warning")
			return
		}

		// Re-verify liveness, scheduler ownership, Hub target eligibility
		// (availability, cleanup/land state, writable permission, session/Hub/disk
		// worktree alignment, workdir consistency, dual-root window ownership), and
		// liveRunHandle transition IMMEDIATELY AFTER ReplaceTargetRun and BEFORE
		// launching backend.
		turnCtx, turnCancel := context.WithCancel(context.Background())
		canProceed := !a.winClosed.Load() && mgr != nil && !mgr.IsClosed() && a.ai.mgrAtomic.Load() == mgr
		ineligibleReason := ""
		if canProceed && isLive && slotDir != "" && !hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID) {
			canProceed = false
		}
		if canProceed {
			cur := hub.Target(targetID)
			if cur == nil || cur.RunID != nextRunID ||
				cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted || cur.ExecState == ai.ExecStopping ||
				cur.ExecState.IsTerminal() {
				canProceed = false
			} else if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, cur, snap.ID, effWorkdir, wantWritable); !ok {
				canProceed = false
				ineligibleReason = reason
			}
		}
		if canProceed && isLive {
			if err := a.verifyLiveTargetPhysicalIdentity(snap.ID); err != nil {
				canProceed = false
				ineligibleReason = "live_physical_dir_drift"
			}
		}
		if canProceed && liveHandle != nil && !liveHandle.beginLaunch(turnCancel) {
			canProceed = false
		}
		if !canProceed {
			turnCancel()
			if liveHandle != nil {
				liveHandle.abortBeforeLaunch()
			}
			markLiveHolderInterruptedCAS(hub, targetID, nextRunID)
			var nextEntry *ai.LiveWriteEntry
			var hasNext bool
			a.syncMu.Lock()
			if acquiredLiveLock {
				nextEntry, hasNext = hub.Scheduler().CompleteRunAndTakeNext(slotDir, targetID, nextRunID)
			}
			delete(a.ai.liveLaunching, targetID)
			droppedPending, droppedMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
			a.syncMu.Unlock()
			if hasNext && nextEntry != nil {
				go dispatchWokenLiveWriteEntry(hub, a, slotDir, nextEntry)
			}
			if strings.TrimSpace(a.ai.activeID) == "" || strings.TrimSpace(a.ai.activeID) == strings.TrimSpace(snap.ID) {
				if strings.TrimSpace(a.ai.input) == "" && strings.TrimSpace(prompt) != "" {
					a.setComposerTextProgrammatic(prompt, ComposerEditProgram)
				}
				if len(a.ai.attachments) == 0 && len(attach) > 0 {
					a.replaceComposerAttachmentsProgrammatic(attach)
				}
			} else if strings.TrimSpace(prompt) != "" || len(attach) > 0 {
				a.recoverUnsentPromptForSessionWithOrigin(mgr, snap.ID, targetID, nextRunID, promptOrigin, []ai.QueuedPrompt{{
					Text:        prompt,
					Attachments: append([]ai.ContextAttachment(nil), attach...),
					QueuedAt:    time.Now(),
				}}, isWorktreeIdentityReason(ineligibleReason))
			}
			if len(droppedPending) > 0 {
				eligDropped, staleDropped, _, _, _, _ := resolveManagedLiveFollowUps(mgr, snap.ID, droppedPending, droppedMeta, backendID)
				if len(staleDropped) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
					addPendingReconfirmEntriesIdempotent(mgr, snap.ID, staleDropped...)
				}
				if len(eligDropped) > 0 {
					recs := recoveredItemsFromManagedLiveFollowUps(eligDropped, droppedMeta, targetID, nextRunID, promptOrigin)
					a.recoverUnsentRecoveredItemsForSession(mgr, snap.ID, recs, isWorktreeIdentityReason(ineligibleReason))
				}
			}
			if ineligibleReason != "" && !a.winClosed.Load() {
				msg := a.launchIneligibleMessage(ineligibleReason)
				a.statusMsg = msg
				a.notifyToast(a.tr("无法启动目标任务", "Could Not Start Target Task"), msg, "warning")
			}
			return
		}

		a.ai.forkNext = false
		a.clearActiveComposerDoc(snap.ID, ComposerEditClear)
		a.ai.popover = ""
		a.ai.aiStreamScroll.pinToBottom()
		a.ai.sessionsDirty.Store(true)

		sessID := snap.ID
		sessPtr := sess
		cancelPrefix := "live-resume:"
		if !isLive {
			cancelPrefix = "wt-resume:"
		}
		cancelKey := cancelPrefix + targetID + ":" + nextRunID
		a.registerDelegateCancel(cancelKey, sessID, turnCancel)
		registerActiveTurnRun(sessID, targetID, nextRunID)
		go func() {
			defer func() {
				turnCancel()
				a.clearDelegateCancel(cancelKey)
				if liveHandle != nil {
					liveHandle.finish()
				}
				unregisterActiveTurnRun(sessID, nextRunID)
			}()
			curPrompt := prompt
			curAttach := attach
			curBackendID := backendID
			curBackendInst := initialBackendInst
			curModel := strings.TrimSpace(snap.Model)
			curContextEpoch := snap.ContextEpoch
			isFollowUpTurn := false
			var runErr error
			var preBackendReason string
			var lastPreBackendRejected bool
			var nextEntry *ai.LiveWriteEntry
			var hasNext bool
			var cancelledPending []ai.QueuedPrompt
			var pendingIdentityInvalid bool
			for {
				sessEpochDrifted := capturedSessEpoch != 0 && mgr.SessionEpoch(sessID) != capturedSessEpoch
				physDriftPreBackend := isLive && ((liveHandle != nil && liveHandle.verifyOrDrifted() != nil) || a.verifyLiveTargetPhysicalIdentity(sessID) != nil)
				abortedPreBackend := turnCtx.Err() != nil ||
					(liveHandle != nil && liveHandle.isCancelRequested()) ||
					a.winClosed.Load() || mgr.IsClosed() || a.ai.mgrAtomic.Load() != mgr ||
					(isLive && slotDir != "" && !hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID)) ||
					physDriftPreBackend ||
					sessEpochDrifted
				if physDriftPreBackend {
					pendingIdentityInvalid = true
					preBackendReason = "live_physical_dir_drift"
				}
				if !abortedPreBackend {
					cur := hub.Target(targetID)
					if cur == nil || cur.RunID != nextRunID ||
						cur.ExecState == ai.ExecCanceled || cur.ExecState == ai.ExecInterrupted || cur.ExecState == ai.ExecStopping ||
						cur.ExecState.IsTerminal() {
						abortedPreBackend = true
					} else if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, cur, sessID, effWorkdir, wantWritable); !ok {
						abortedPreBackend = true
						if isWorktreeIdentityReason(reason) {
							pendingIdentityInvalid = true
						}
					}
				}
				if abortedPreBackend {
					if sessEpochDrifted {
						runErr = ai.WrapPreBackendRejection(ai.ErrSessionReplaced)
						pendingIdentityInvalid = true
					} else {
						runErr = context.Canceled
					}
					lastPreBackendRejected = true
					markLiveHolderInterruptedCAS(hub, targetID, nextRunID)
					if strings.TrimSpace(curPrompt) != "" || len(curAttach) > 0 {
						cancelledPending = append(cancelledPending, ai.QueuedPrompt{
							Text:        curPrompt,
							Attachments: append([]ai.ContextAttachment(nil), curAttach...),
							QueuedAt:    time.Now(),
						})
					}
				} else {
					beforeReconfirmMatches := countMatchingPendingEntries(mgr.PendingReconfirmEntries(sessID), curPrompt, curAttach)
					runCtx := ai.WithExpectedContextEpoch(ai.WithExpectedBackendID(ai.WithExpectedModel(turnCtx, curModel), curBackendID), curContextEpoch)
					if curBackendInst != nil || isFollowUpTurn {
						runCtx = ai.WithExpectedBackendInst(runCtx, curBackendInst)
					}
					if !isLive && wtWorkdir != "" {
						runErr = mgr.SendPromptInWorktreeWait(runCtx, sessPtr, curBackendID, curPrompt, curAttach, wtWorkdir)
					} else {
						runErr = mgr.SendPromptWait(runCtx, sessPtr, curBackendID, curPrompt, curAttach)
					}
					preBackendRejected := ai.IsPreBackendRejection(runErr)
					reason, uiPreBackend := isPreBackendRejectError(runErr)
					if !preBackendRejected {
						reason = ""
						uiPreBackend = false
					}
					lastPreBackendRejected = preBackendRejected
					if preBackendRejected {
						preBackendReason = reason
						if isWorktreeIdentityReason(reason) {
							pendingIdentityInvalid = true
						}
						if strings.TrimSpace(curPrompt) != "" || len(curAttach) > 0 {
							afterReconfirmMatches := countMatchingPendingEntries(mgr.PendingReconfirmEntries(sessID), curPrompt, curAttach)
							if afterReconfirmMatches <= beforeReconfirmMatches {
								unsentItem := ai.QueuedPrompt{
									Text:        curPrompt,
									Attachments: append([]ai.ContextAttachment(nil), curAttach...),
									QueuedAt:    time.Now(),
								}
								if errors.Is(runErr, ai.ErrSessionPolicyDrift) && !a.winClosed.Load() && !mgr.IsClosed() {
									addPendingReconfirmEntriesIdempotent(mgr, sessID, unsentItem)
									a.ai.sessionsDirty.Store(true)
								} else {
									cancelledPending = append(cancelledPending, unsentItem)
								}
							}
						}
					}
					if errors.Is(runErr, ai.ErrWorktreeUnavailable) {
						pendingIdentityInvalid = true
					}
					if runErr == nil {
						if pending, pendingMeta := a.takeLivePendingFollowUpsWithMeta(targetID); len(pending) > 0 {
							cur := hub.Target(targetID)
							epochOK := capturedSessEpoch == 0 || mgr.SessionEpoch(sessID) == capturedSessEpoch
							if !epochOK {
								pendingIdentityInvalid = true
							}
							canFollow := epochOK && turnCtx.Err() == nil &&
								(liveHandle == nil || !liveHandle.isCancelRequested()) &&
								!a.winClosed.Load() && !mgr.IsClosed() && a.ai.mgrAtomic.Load() == mgr &&
								(!isLive || slotDir == "" || hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID)) &&
								(!isLive || ((liveHandle == nil || liveHandle.verifyOrDrifted() == nil) && a.verifyLiveTargetPhysicalIdentity(sessID) == nil)) &&
								cur != nil && cur.RunID == nextRunID &&
								cur.ExecState != ai.ExecCanceled && cur.ExecState != ai.ExecInterrupted && cur.ExecState != ai.ExecStopping &&
								!cur.ExecState.IsTerminal()
							if canFollow {
								if policy, hasPolicy := mgr.LatestEffectivePolicy(sessID); hasPolicy && policy.Initialized {
									if policy.Deleted || policy.PendingRebind ||
										(wantWritable && (policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan || policy.Approval == ai.ApprovalReadOnly)) ||
										sessionPolicyBindingDriftReason(snap, policy, wantWritable) != "" {
										canFollow = false
									}
								}
							}
							if canFollow {
								var followReason string
								canFollow, followReason = a.canLaunchManagedTargetWithPolicy(hub, cur, sessID, effWorkdir, wantWritable)
								if !canFollow && isWorktreeIdentityReason(followReason) {
									pendingIdentityInvalid = true
								}
							}
							eligible, stale, resolvedBID, resolvedInst, resolvedModel, resolvedContextEpoch := resolveManagedLiveFollowUps(mgr, sessID, pending, pendingMeta, curBackendID)
							if len(stale) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
								addPendingReconfirmEntriesIdempotent(mgr, sessID, stale...)
								a.ai.sessionsDirty.Store(true)
							}
							if canFollow && len(eligible) > 0 {
								curBackendID = resolvedBID
								curBackendInst = resolvedInst
								curModel = resolvedModel
								curContextEpoch = resolvedContextEpoch
								isFollowUpTurn = true
								if firstMeta, ok := pendingMeta[eligible[0].ID]; ok && firstMeta.origin.HasOrigin {
									promptOrigin = firstMeta.origin
									promptOrigin.Scope = firstMeta.origin.Scope.Clone()
								} else if curSnap, ok := mgr.SessionSnapshot(sessID); ok {
									promptOrigin = captureUnsentPromptOriginWithMgr(mgr, curSnap, cur)
									if capturedSessEpoch != 0 {
										promptOrigin.SessionEpoch = capturedSessEpoch
									}
								}
								curPrompt, curAttach = ai.MergeQueuedPrompts(eligible)
								continue
							}
							if !canFollow && len(eligible) > 0 {
								cancelledPending = append(cancelledPending, eligible...)
							}
						}
					}

					execState := ai.ExecCompleted
					liveDrifted := isLive && ((liveHandle != nil && liveHandle.verifyOrDrifted() != nil) || a.verifyLiveTargetPhysicalIdentity(sessID) != nil)
					if errors.Is(runErr, ai.ErrTurnStillStopping) {
						// Reflect ExecStopping and KEEP LiveWriteScheduler held until backend genuinely exits!
						if !liveDrifted {
							updateTargetExecStateCASRun(hub, targetID, nextRunID, ai.ExecStopping)
						}
						<-mgr.SessionExitChan(sessID)
						if liveDrifted || (isLive && ((liveHandle != nil && liveHandle.verifyOrDrifted() != nil) || a.verifyLiveTargetPhysicalIdentity(sessID) != nil)) {
							execState = ai.ExecInterrupted
							pendingIdentityInvalid = true
						} else {
							execState = ai.ExecCanceled
						}
					} else {
						<-mgr.SessionExitChan(sessID)
						if liveDrifted || (isLive && ((liveHandle != nil && liveHandle.verifyOrDrifted() != nil) || a.verifyLiveTargetPhysicalIdentity(sessID) != nil)) {
							execState = ai.ExecInterrupted
							pendingIdentityInvalid = true
						} else if runErr != nil {
							if preBackendRejected {
								if errors.Is(runErr, context.Canceled) && !uiPreBackend {
									execState = ai.ExecCanceled
								} else {
									execState = ai.ExecInterrupted
								}
							} else if errors.Is(runErr, context.Canceled) {
								execState = ai.ExecCanceled
							} else {
								execState = ai.ExecFailed
							}
						}
					}

					var wtMeta *delegationWorktreeMeta
					var touchedFiles []string
					if !isLive && wtWorkdir != "" && !preBackendRejected {
						baseSHA := ""
						if cur := hub.Target(targetID); cur != nil {
							baseSHA = cur.EffectiveDiffBaseSHA()
						}
						wtMeta, touchedFiles = probeDelegationWorktreeMeta(wtWorkdir, baseSHA)
					}

					for attempt := 0; attempt < 3; attempt++ {
						cur := hub.Target(targetID)
						if cur == nil || cur.RunID != nextRunID || cur.ExecState.IsTerminal() {
							break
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
						if err := hub.UpsertTargetCASRun(cur, nextRunID, prevVer); err == nil || !errors.Is(err, ai.ErrVersionConflict) {
							break
						}
					}
				}

				// Atomically drain any follow-up that arrived during Hub update; otherwise
				// release LiveWriteScheduler and clear liveLaunching together under syncMu.
				a.syncMu.Lock()
				latePending, latePendingMeta := a.takeLivePendingFollowUpsWithMetaLocked(targetID)
				epochOKLate := capturedSessEpoch == 0 || mgr.SessionEpoch(sessID) == capturedSessEpoch
				if !epochOKLate && len(latePending) > 0 {
					pendingIdentityInvalid = true
				}
				canContinueFollowUp := runErr == nil && len(latePending) > 0 &&
					epochOKLate &&
					turnCtx.Err() == nil &&
					(liveHandle == nil || !liveHandle.isCancelRequested()) &&
					!a.winClosed.Load() && !mgr.IsClosed() && a.ai.mgrAtomic.Load() == mgr &&
					(!isLive || slotDir == "" || hub.Scheduler().IsActiveHolder(slotDir, targetID, nextRunID)) &&
					(!isLive || ((liveHandle == nil || liveHandle.verifyOrDrifted() == nil) && a.verifyLiveTargetPhysicalIdentity(sessID) == nil))
				if canContinueFollowUp {
					a.syncMu.Unlock()
					if cur := hub.Target(targetID); cur != nil && cur.RunID == nextRunID {
						policyOK := true
						if policy, hasPolicy := mgr.LatestEffectivePolicy(sessID); hasPolicy && policy.Initialized {
							if policy.Deleted || policy.PendingRebind ||
								(wantWritable && (policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan || policy.Approval == ai.ApprovalReadOnly)) ||
								sessionPolicyBindingDriftReason(snap, policy, wantWritable) != "" {
								policyOK = false
							}
						}
						if ok, reason := a.canLaunchManagedTargetWithPolicy(hub, cur, sessID, effWorkdir, wantWritable); policyOK && ok {
							eligible, stale, resolvedBID, resolvedInst, resolvedModel, resolvedContextEpoch := resolveManagedLiveFollowUps(mgr, sessID, latePending, latePendingMeta, curBackendID)
							if len(stale) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
								addPendingReconfirmEntriesIdempotent(mgr, sessID, stale...)
								a.ai.sessionsDirty.Store(true)
							}
							if len(eligible) > 0 {
								updateTargetExecStateCASRun(hub, targetID, nextRunID, ai.ExecRunning)
								invalidateTargetVerificationCAS(hub, targetID)
								curBackendID = resolvedBID
								curBackendInst = resolvedInst
								curModel = resolvedModel
								curContextEpoch = resolvedContextEpoch
								isFollowUpTurn = true
								if firstMeta, ok := latePendingMeta[eligible[0].ID]; ok && firstMeta.origin.HasOrigin {
									promptOrigin = firstMeta.origin
									promptOrigin.Scope = firstMeta.origin.Scope.Clone()
								} else if curSnap, ok := mgr.SessionSnapshot(sessID); ok {
									promptOrigin = captureUnsentPromptOriginWithMgr(mgr, curSnap, cur)
									if capturedSessEpoch != 0 {
										promptOrigin.SessionEpoch = capturedSessEpoch
									}
								}
								curPrompt, curAttach = ai.MergeQueuedPrompts(eligible)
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
				if liveHandle != nil {
					liveHandle.finish()
				}
				if acquiredLiveLock {
					nextEntry, hasNext = hub.Scheduler().CompleteRunAndTakeNext(slotDir, targetID, nextRunID)
				}
				delete(a.ai.liveLaunching, targetID)
				a.syncMu.Unlock()
				if len(latePending) > 0 {
					eligLate, staleLate, _, _, _, _ := resolveManagedLiveFollowUps(mgr, sessID, latePending, latePendingMeta, curBackendID)
					if len(staleLate) > 0 && !a.winClosed.Load() && !mgr.IsClosed() {
						addPendingReconfirmEntriesIdempotent(mgr, sessID, staleLate...)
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
					addPendingReconfirmEntriesIdempotent(mgr, sessID, cancelledPending...)
				}
			} else {
				a.postUI(func() {
					a.ai.sessionsDirty.Store(true)
					if a.ai.mgrAtomic.Load() != mgr {
						if len(cancelledPending) > 0 {
							a.recoverUnsentPromptForSessionWithOrigin(mgr, sessID, targetID, nextRunID, promptOrigin, cancelledPending, pendingIdentityInvalid)
						}
						return
					}
					if runErr != nil && !errors.Is(runErr, context.Canceled) && !a.winClosed.Load() {
						title := a.tr("AI 发送失败", "AI Send Failed")
						msg := runErr.Error()
						if preBackendReason != "" {
							msg = a.launchIneligibleMessage(preBackendReason)
						} else if !lastPreBackendRejected && (errors.Is(runErr, ai.ErrSessionReplaced) || errors.Is(runErr, ai.ErrSessionVersionConflict)) {
							title = a.tr("执行已完成但会话未保存", "Turn Ran, Session Not Saved")
							if errors.Is(runErr, ai.ErrSessionReplaced) {
								msg = a.tr("当前回合已执行，但会话已在其他窗口被删除或替换，无法保存本次对话记录。", "The turn already executed, but this session was deleted or replaced in another window and could not be saved.")
							} else {
								msg = a.tr("当前回合已执行，但会话在其他窗口发生了冲突更改，无法保存本次对话记录。", "The turn already executed, but this session changed concurrently in another window and could not be saved.")
							}
							a.statusMsg = msg
						}
						a.notifyToast(title, msg, "error")
					}
					if len(cancelledPending) > 0 {
						a.recoverUnsentPromptForSessionWithOrigin(mgr, sessID, targetID, nextRunID, promptOrigin, cancelledPending, pendingIdentityInvalid)
					}
				})
			}
		}()
		return
	}

	if capturedSessEpoch != 0 && a.ai.mgr.SessionEpoch(snap.ID) != capturedSessEpoch {
		preserveComposerOnSyncAbort(ai.WrapPreBackendRejection(ai.ErrSessionReplaced))
		return
	}
	if policy, ok := a.ai.mgr.LatestEffectivePolicy(snap.ID); ok && policy.Initialized && policy.Deleted {
		preserveComposerOnSyncAbort(ai.ErrSessionReplaced)
		return
	}

	trackedTargetID := ""
	trackedRunID := ""
	if spec != nil && strings.TrimSpace(spec.TargetID) != "" {
		trackedTargetID = strings.TrimSpace(spec.TargetID)
		if strings.TrimSpace(spec.RunID) != "" {
			trackedRunID = strings.TrimSpace(spec.RunID)
			registerActiveTurnRun(snap.ID, trackedTargetID, trackedRunID)
		}
	}
	asyncOrigin := captureUnsentPromptOriginWithMgr(a.ai.mgr, snap, spec)
	if capturedSessEpoch != 0 {
		asyncOrigin.SessionEpoch = capturedSessEpoch
	}
	sendKey := a.currentComposerSessionKey(snap.ID)
	if capturedSessEpoch != 0 {
		sendKey.SessionEpoch = capturedSessEpoch
	}
	a.syncMu.Lock()
	if a.ai.asyncSendSeq == nil {
		a.ai.asyncSendSeq = make(map[string]uint64)
	}
	a.ai.asyncSendSeq[snap.ID]++
	curSendSeq := a.ai.asyncSendSeq[snap.ID]
	if a.ai.asyncSendOrigins == nil {
		a.ai.asyncSendOrigins = make(map[string]asyncSendOrigin)
	}
	a.ai.asyncSendOrigins[snap.ID] = asyncSendOrigin{
		mgr:        a.ai.mgr,
		epoch:      capturedSessEpoch,
		sendSeq:    curSendSeq,
		prompt:     prompt,
		targetID:   trackedTargetID,
		runID:      trackedRunID,
		origin:     asyncOrigin,
		sessionKey: sendKey,
	}
	a.syncMu.Unlock()
	sendErr := a.ai.mgr.SendPromptForBackendTarget(sess, backendID, initialBackendInst, snap.Model, snap.ContextEpoch, prompt, attach, a.ai.forkNext)
	if sendErr != nil {
		a.syncMu.Lock()
		if a.ai.asyncSendOrigins != nil {
			if cur, ok := a.ai.asyncSendOrigins[snap.ID]; ok && cur.sendSeq == curSendSeq {
				delete(a.ai.asyncSendOrigins, snap.ID)
			}
		}
		a.syncMu.Unlock()
		if trackedRunID != "" {
			unregisterActiveTurnRun(snap.ID, trackedRunID)
		}
		a.notifyToast(a.tr("AI 发送失败", "AI Send Failed"), sendErr.Error(), "error")
		if a.ai.activeID == snap.ID || strings.TrimSpace(a.ai.activeID) == "" {
			if a.ai.input == "" {
				a.setComposerTextProgrammatic(prompt, ComposerEditProgram)
			}
			if len(a.ai.attachments) == 0 && len(attach) > 0 {
				a.replaceComposerAttachmentsProgrammatic(attach)
			}
		}
		return
	}
	if trackedRunID != "" {
		exitCh := a.ai.mgr.SessionExitChan(snap.ID)
		go func(sid, rid string, ch <-chan struct{}) {
			<-ch
			unregisterActiveTurnRun(sid, rid)
		}(snap.ID, trackedRunID, exitCh)
	}
	a.ai.forkNext = false
	postClearRev := a.clearActiveComposerDoc(snap.ID, ComposerEditClear)
	a.syncMu.Lock()
	if a.ai.asyncSendOrigins != nil {
		if cur, ok := a.ai.asyncSendOrigins[snap.ID]; ok && cur.sendSeq == curSendSeq {
			cur.composerRev = postClearRev
			a.ai.asyncSendOrigins[snap.ID] = cur
		}
	}
	a.syncMu.Unlock()
	a.ai.popover = ""
	a.ai.aiStreamScroll.pinToBottom()
	a.ai.sessionsDirty.Store(true)
}

func (a *App) refreshAISlashCommands(scope string) []ai.SlashCommand {
	rootDirs := a.aiContextRoots(scope)
	key := strings.Join(rootDirs, "\x00")
	if !a.ai.slashDirty && a.ai.slashRoots == key && len(a.ai.slashCommands) > 0 {
		return a.ai.slashCommands
	}
	a.ai.slashRoots = key
	var cliCmds []string
	if a.ai.mgr != nil {
		cliCmds = a.ai.mgr.CLISlashCommands()
	}
	a.ai.slashCommands = ai.DiscoverSlashCommands(rootDirs, cliCmds)
	a.ai.slashDirty = false
	return a.ai.slashCommands
}

func (a *App) tryHandleSlashSubmit(sess *ai.Session, cmdName, args string) bool {
	if sess == nil || a.ai.mgr == nil {
		return false
	}
	snap, _, _, ok := a.ai.mgr.SnapshotSession(sess.ID)
	if !ok {
		snap = *sess
	}
	// A complete command may be pasted without ever opening the palette.
	// Retry a cache miss once so a newly created skill takes effect immediately.
	find := func() *ai.SlashCommand {
		all := a.refreshAISlashCommands(a.aiEffectiveScope(snap))
		for i := range all {
			cmd := &all[i]
			if strings.EqualFold(cmd.Name, cmdName) || slices.ContainsFunc(cmd.Aliases, func(alias string) bool { return strings.EqualFold(alias, cmdName) }) {
				return cmd
			}
		}
		return nil
	}
	cached := !a.ai.slashDirty && len(a.ai.slashCommands) > 0
	matched := find()
	if cached && matched == nil {
		a.ai.slashDirty = true
		matched = find()
	}

	clearInput := func() {
		a.clearComposerTextProgrammatic(ComposerEditProgram)
		a.ai.popover = ""
	}

	if matched == nil {
		// On Claude Code CLI or ACP CLI, unknown `/cmd` may be a CLI built-in or plugin command: forward natively!
		if snap.BackendKind == ai.BackendClaudeCLI || snap.BackendKind == ai.BackendACP {
			return false
		}
		a.statusMsg = fmt.Sprintf(a.tr("未知命令 /%s，输入 /help 查看全部命令", "Unknown command /%s; type /help"), cmdName)
		return true
	}

	switch matched.Name {
	case "model":
		if args == "" {
			clearInput()
			a.ai.popover = "settings"
			a.ai.customModelInput = snap.Model
			a.ai.customModelOpen = false
			a.probeClaudeCLIAsync(false)
			return true
		}
		if err := a.applyAIModelSelectionErr(snap.ID, snap.BackendID, snap.BackendKind, args); err != nil {
			return true
		}
		clearInput()
		a.notifyToast(a.tr("已切换 AI 模型", "Model Updated"), args, "info")
		return true

	case "effort":
		if args == "" {
			clearInput()
			a.ai.popover = "settings"
			return true
		}
		ef := strings.ToLower(strings.TrimSpace(args))
		switch ef {
		case "default", "auto", "none", "off":
			ef = ""
		case "med":
			ef = "medium"
		case "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			clearInput()
			a.ai.popover = "settings"
			a.statusMsg = fmt.Sprintf(a.tr("不支持的思考强度 %q（可选 minimal/low/medium/high/xhigh/max）", "Unknown effort %q"), args)
			return true
		}
		if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Effort = ef }); err != nil {
			a.notifySessionUpdateError(err)
			return true
		}
		clearInput()
		lbl := ef
		if lbl == "" {
			lbl = a.tr("默认", "default")
		}
		a.notifyToast(a.tr("已调整思考强度", "Reasoning Effort Updated"), lbl, "info")
		return true

	case "fast":
		cur := ai.IsFastServiceTier(snap.ServiceTier)
		nextOn := !cur
		switch strings.ToLower(strings.TrimSpace(args)) {
		case "on", "true", "1", "fast", "priority":
			nextOn = true
		case "off", "false", "0", "default", "standard":
			nextOn = false
		}
		if err := a.setAIFastModeErr(snap, nextOn); err != nil {
			return true
		}
		clearInput()
		return true

	case "permission":
		if args == "" {
			clearInput()
			a.ai.popover = "settings"
			return true
		}
		switch strings.ToLower(args) {
		case "review", "acceptedits", "accept_edits", "default":
			if err := a.applyAIPermissionPolicyErr(snap.ID, ai.ApprovalReview); err == nil {
				clearInput()
			}
		case "auto":
			if err := a.applyAIPermissionPolicyErr(snap.ID, ai.ApprovalAuto); err == nil {
				clearInput()
			}
		case "bypass", "bypasspermissions", "yolo":
			if err := a.applyAIPermissionPolicyErr(snap.ID, ai.ApprovalBypass); err == nil {
				clearInput()
			}
		case "dontask", "dont_ask", "readonly":
			if err := a.applyAIPermissionPolicyErr(snap.ID, ai.ApprovalReadOnly); err == nil {
				clearInput()
			}
		case "plan":
			if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Mode = ai.ModePlan }); err != nil {
				a.notifySessionUpdateError(err)
				return true
			}
			clearInput()
			a.notifyToast(a.tr("已切换模式", "Mode Updated"), "Plan (只读规划)", "info")
		case "ask":
			if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Mode = ai.ModeAsk }); err != nil {
				a.notifySessionUpdateError(err)
				return true
			}
			clearInput()
			a.notifyToast(a.tr("已切换模式", "Mode Updated"), "Ask (只读问答)", "info")
		case "agent":
			if a.isSessionContractReadOnly(snap) {
				clearInput()
				a.refuseReadOnlyModeEscalation()
				return true
			}
			if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Mode = ai.ModeAgent }); err != nil {
				a.notifySessionUpdateError(err)
				return true
			}
			clearInput()
			a.notifyToast(a.tr("已切换模式", "Mode Updated"), "Agent", "info")
		default:
			clearInput()
			a.ai.popover = "settings"
			a.statusMsg = fmt.Sprintf(a.tr("未识别权限 %q，已打开会话设置", "Unknown policy %q"), args)
		}
		return true

	case "mcp":
		clearInput()
		return a.handleMCPSlashCommand(sess, snap, args)

	case "delegate":
		if snap.Mode != ai.ModeAgent {
			a.ai.popover = ""
			a.statusMsg = a.tr("请先切换到 Agent 模式再分派子任务。", "Switch to Agent mode before delegating.")
			return true
		}
		if args == "" {
			a.setComposerTextProgrammatic("/delegate ", ComposerEditProgram)
			a.ai.focusComposerEnd = true
			a.ai.popover = ""
			a.statusMsg = a.tr("输入子任务，可按行分别指定。", "Enter one subtask per line.")
			return true
		}
		a.sendRawAIPrompt(sess, a.tr("请将以下任务分派给子代理，核对各项结果后汇总。如果无法分派，请明确说明。", "Delegate these tasks to subagents, verify their results, and summarize. Report if delegation is unavailable.")+"\n"+args)
		return true
	case "agent":
		if a.isSessionContractReadOnly(snap) {
			if args == "" {
				clearInput()
			}
			a.refuseReadOnlyModeEscalation()
			return true
		}
		if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Mode = ai.ModeAgent }); err != nil {
			a.notifySessionUpdateError(err)
			return true
		}
		a.statusMsg = a.tr("已切换到 Agent 模式", "Switched to Agent mode")
		if args != "" {
			a.sendRawAIPrompt(sess, args)
		} else {
			clearInput()
		}
		return true

	case "plan":
		if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Mode = ai.ModePlan }); err != nil {
			a.notifySessionUpdateError(err)
			return true
		}
		a.statusMsg = a.tr("已切换到 Plan 只读规划模式", "Switched to Plan mode")
		if args != "" {
			a.sendRawAIPrompt(sess, args)
		} else {
			clearInput()
		}
		return true

	case "ask":
		if err := a.ai.mgr.UpdateSessionErr(snap.ID, func(s *ai.Session) { s.Mode = ai.ModeAsk }); err != nil {
			a.notifySessionUpdateError(err)
			return true
		}
		a.statusMsg = a.tr("已切换到 Ask 问答模式", "Switched to Ask mode")
		if args != "" {
			a.sendRawAIPrompt(sess, args)
		} else {
			clearInput()
		}
		return true

	case "new":
		clearInput()
		a.newAIDraftSession()
		a.statusMsg = a.tr("已开启新对话", "Started new conversation")
		return true

	case "import":
		clearInput()
		a.openAIImportHistoryModal()
		return true

	case "fork":
		clearInput()
		if forked, err := a.ai.mgr.ForkSession(snap.WorkspaceRoot, snap.ID); err == nil && forked != nil {
			a.selectAIConversation(forked.ID)
			a.ai.forkNext = forked.CLISessionID != ""
			a.ai.sessionsDirty.Store(true)
			a.notifyToast(a.tr("已创建对话分支", "Forked Conversation"), forked.Title, "info")
		}
		return true

	case "export":
		clearInput()
		if exportSnap, _, _, ok := a.ai.mgr.SnapshotSession(snap.ID); ok {
			a.pendingClipboard = ai.ExportMarkdown(&exportSnap)
			a.notifyToast(a.tr("已导出 Markdown", "Exported Markdown"), a.tr("已复制完整对话到剪贴板", "Copied conversation to clipboard"), "success")
		}
		return true

	case "help":
		clearInput()
		a.ai.mgr.AppendLocalNote(snap.ID, "/help", a.buildAISlashHelpMarkdown(snap))
		return true

	case "compact":
		if snap.BackendKind == ai.BackendClaudeCLI {
			a.sendRawAIPrompt(sess, "/compact")
		} else {
			a.sendRawAIPrompt(sess, "请用精简条目总结我们到目前为止的上下文、已改文件、关键结论与下一步计划，以便继续高效推进。")
		}
		return true

	case "review":
		if att := a.buildGitDiffAttachment(); att != nil {
			a.addAIAttachment(*att)
		}
		if tab := a.currentTab(); tab != nil && tab.doc != nil {
			a.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: tab.doc.RelPath, Path: tab.doc.RelPath})
		}
		p := "请审查当前工作区未提交的 Git 改动与打开文件，重点检查边界条件、并发安全、错误处理和潜在 Bug，并给出具体 `file:line` 建议。"
		if args != "" {
			p += "\n额外关注：" + args
		}
		a.sendRawAIPrompt(sess, p)
		return true

	case "test":
		if att := a.buildFailingTestsAttachment(); att != nil {
			a.addAIAttachment(*att)
		}
		p := "请运行或分析当前失败的 Go 测试，定位根因并在编辑缓冲区中修复，最后重跑测试验证通过。"
		if args != "" {
			p += "\n补充要求：" + args
		}
		a.sendRawAIPrompt(sess, p)
		return true

	case "fix":
		if att := a.buildDiagnosticsAttachment(); att != nil {
			a.addAIAttachment(*att)
		}
		p := "请检查当前文件和工作区的 gopls 编译诊断错误，直接在编辑缓冲区中修复并验证编译通过。"
		if args != "" {
			p += "\n补充说明：" + args
		}
		a.sendRawAIPrompt(sess, p)
		return true

	case "explain":
		if tab := a.currentTab(); tab != nil && tab.doc != nil {
			a.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: tab.doc.RelPath, Path: tab.doc.RelPath})
		}
		p := "请清晰解析当前文件/上下文的核心架构、数据流与关键调用链路，并标注重要 `file:line`。"
		if args != "" {
			p += "\n重点问题：" + args
		}
		a.sendRawAIPrompt(sess, p)
		return true

	case "debug":
		if att := a.buildDebugContextAttachment(); att != nil {
			a.addAIAttachment(*att)
		}
		p := "请结合当前 Delve 调试器的调用栈、断点与局部变量状态分析异常根因，并给出修复方案。"
		if args != "" {
			p += "\n补充说明：" + args
		}
		a.sendRawAIPrompt(sess, p)
		return true

	case "diff":
		if att := a.buildGitDiffAttachment(); att != nil {
			a.addAIAttachment(*att)
		}
		p := "请总结当前 Git Diff 的全部变更点、潜在风险，并拟定一条清晰规范的 Conventional Commit 提交信息。"
		if args != "" {
			p += "\n补充要求：" + args
		}
		a.sendRawAIPrompt(sess, p)
		return true
	}

	// Local commands and skills take precedence over CLI-reported suggestions.
	if snap.BackendKind == ai.BackendClaudeCLI && matched.ClaudeNative() {
		raw := "/" + matched.Name
		if args != "" {
			raw += " " + args
		}
		a.sendRawAIPrompt(sess, raw)
		return true
	}
	if matched.FilePath != "" && a.eng != nil {
		expanded, err := matched.ContextPrompt(args, a.eng.WorkspaceRoots(), a.eng.RootDir())
		if err != nil || strings.TrimSpace(expanded) == "" {
			a.ai.slashDirty = true
			a.ai.popover = ""
			a.notifyToast(a.tr("无法读取本地命令或技能", "Cannot read local command or skill"), matched.Name+" · "+a.tr("请检查文件后重试，草稿已保留。", "Check the file and retry. The draft was kept."), "error")
			return true
		}
		a.sendRawAIPrompt(sess, expanded)
		return true
	}
	raw := "/" + matched.Name
	if args != "" {
		raw += " " + args
	}
	a.sendRawAIPrompt(sess, raw)
	return true
}

func (a *App) buildAISlashHelpMarkdown(sess ai.Session) string {
	mcpArgs, mcpDesc := a.mcpSlashCommandHints(sess)
	return strings.TrimSpace(`
### 可用斜杠命令（输入 ` + "`/`" + ` 唤起）

- ` + "`/delegate <子任务>`" + ` · 在 Agent 模式下指定分工，可按行列出多项，主 Agent 核对并汇总。
- ` + "`/model [模型名]`" + `：打开会话设置，或直接切换模型（如 ` + "`/model opus`" + `、` + "`/model gpt-5.4`" + `）
- ` + "`/effort [default|minimal|low|medium|high|xhigh|max]`" + `：切换模型思考强度
- ` + "`/fast [on|off]`" + `：切换 ⚡ Fast 低延迟模式（` + "`priority / fast`" + `）
- ` + "`/permission [review|auto|bypass|dontAsk]`" + `：切换权限策略（别名 ` + "`/perm`" + `）
- ` + "`/mcp " + mcpArgs + "`" + `：` + mcpDesc + `
- ` + "`/agent`" + ` · ` + "`/plan [任务]`" + ` · ` + "`/ask [问题]`" + `：切换工作模式（` + "`⇧Tab`" + ` 快速开关 Plan 模式）
- ` + "`/review`" + ` · ` + "`/test`" + ` · ` + "`/fix`" + ` · ` + "`/explain`" + ` · ` + "`/debug`" + ` · ` + "`/diff`" + `：自动挂载 IDE 上下文并执行任务
- ` + "`/new`" + `（` + "`/clear`" + `）· ` + "`/import`" + ` · ` + "`/fork`" + ` · ` + "`/compact`" + ` · ` + "`/export`" + `：会话管理与按项目导入本机历史
- 自动发现项目与主目录下的 ` + "`.claude/commands/*.md`" + ` 和 .agents/skills、.agent/skills、.claude/skills 下的技能。可按任务自动选用，也可用 /技能名 手动调用。

**常用快捷键**：` + "`⌘I`" + ` 切换 AI 侧栏 · ` + "`⇧⌘L`" + ` 发送选区 · ` + "`Enter`" + ` 发送 · ` + "`⇧↵`" + ` 换行 · ` + "`⇧Tab`" + ` 切换 Plan · ` + "`⌘↵`" + ` 允许确认
`)
}

func (a *App) activeAIPresetFor(backendID string) *config.AIProviderPreset {
	for i := range a.cfg.AI.Presets {
		if a.cfg.AI.Presets[i].ID == backendID {
			cp := a.cfg.AI.Presets[i]
			return &cp
		}
	}
	return nil
}

func (a *App) fastTierForSession(sess ai.Session) string {
	preset := a.activeAIPresetFor(sess.BackendID)
	var b ai.Backend
	if a.ai.mgr != nil {
		b = a.ai.mgr.Backend(sess.BackendID)
	}
	models := ai.RecommendedModelsForBackend(b, preset, a.ai.fetchedModelsByID[sess.BackendID])
	_, fastTier := ai.EffortsForModel(models, sess.BackendKind, sess.Model)
	return fastTier
}

func (a *App) setAIFastMode(sess ai.Session, enable bool) {
	_ = a.setAIFastModeErr(sess, enable)
}

func (a *App) setAIFastModeErr(sess ai.Session, enable bool) error {
	if sess.ID == "" || a.ai.mgr == nil {
		return nil
	}
	tier := ""
	if enable {
		tier = a.fastTierForSession(sess)
		if tier == "" {
			if sess.BackendKind == ai.BackendClaudeCLI || sess.BackendID == "claude_cli" {
				tier = "fast"
			} else {
				tier = "priority"
			}
		}
	}
	if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(s *ai.Session) {
		s.ServiceTier = tier
	}); err != nil {
		a.notifySessionUpdateError(err)
		return err
	}
	if enable {
		a.statusMsg = a.tr("已开启 ⚡ Fast 低延迟模式", "Fast Mode enabled")
	} else {
		a.statusMsg = a.tr("已关闭 Fast 模式", "Fast Mode disabled")
	}
	return nil
}

func (a *App) toggleAIPlanMode(sess ai.Session) {
	_ = a.toggleAIPlanModeErr(sess)
}

func (a *App) toggleAIPlanModeErr(sess ai.Session) error {
	next := ai.ModePlan
	if sess.Mode == ai.ModePlan {
		next = ai.ModeAgent
	}
	if next == ai.ModeAgent && a.isSessionContractReadOnly(sess) {
		a.refuseReadOnlyModeEscalation()
		return ai.ErrSessionPolicyDrift
	}
	if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(s *ai.Session) {
		s.Mode = next
	}); err != nil {
		a.notifySessionUpdateError(err)
		return err
	}
	a.reconcileRecoveredComposerForSession(sess.ID)
	if next == ai.ModePlan {
		a.statusMsg = a.tr("已开启 Plan 只读规划模式 (⇧Tab 退出)", "Plan Mode ON (⇧Tab to exit)")
	} else {
		a.statusMsg = a.tr("已返回 Agent 编码模式", "Returned to Agent Mode")
	}
	return nil
}

func (a *App) applyAIModelSelection(sessionID, backendID string, kind ai.BackendKind, model string) {
	_ = a.applyAIModelSelectionErr(sessionID, backendID, kind, model)
}

func (a *App) applyAIModelSelectionErr(sessionID, backendID string, kind ai.BackendKind, model string) error {
	model = strings.TrimSpace(model)
	if strings.EqualFold(model, "default") {
		model = ""
	}
	if err := a.ai.mgr.UpdateSessionErr(sessionID, func(s *ai.Session) {
		s.BackendID = backendID
		s.BackendKind = kind
		s.Model = model
	}); err != nil {
		a.notifySessionUpdateError(err)
		return err
	}
	a.reconcileRecoveredComposerForSession(sessionID)
	// Persist chosen model as default for this backend so new sessions inherit it too!
	isPreset := false
	for i := range a.cfg.AI.Presets {
		if a.cfg.AI.Presets[i].ID == backendID {
			a.cfg.AI.Presets[i].Model = model
			isPreset = true
			break
		}
	}
	if !isPreset {
		if a.cfg.AI.BackendModels == nil {
			a.cfg.AI.BackendModels = make(map[string]string)
		}
		if model == "" {
			delete(a.cfg.AI.BackendModels, backendID)
		} else {
			a.cfg.AI.BackendModels[backendID] = model
		}
	}
	a.persistSettings()
	a.syncAIBackends()
	return nil
}

func (a *App) applyAIPermissionPolicy(sessionID string, pol ai.ApprovalPolicy) {
	_ = a.applyAIPermissionPolicyErr(sessionID, pol)
}

func (a *App) applyAIPermissionPolicyErr(sessionID string, pol ai.ApprovalPolicy) error {
	if a.ai.mgr != nil {
		if snap, _, _, ok := a.ai.mgr.SnapshotSession(sessionID); ok && a.isSessionContractReadOnly(snap) {
			if pol != ai.ApprovalReadOnly {
				a.refuseReadOnlyModeEscalation()
				return ai.ErrSessionPolicyDrift
			}
			if err := a.ai.mgr.UpdateSessionErr(sessionID, func(s *ai.Session) {
				s.Approval = ai.ApprovalReadOnly
			}); err != nil {
				a.notifySessionUpdateError(err)
				return err
			}
			a.reconcileRecoveredComposerForSession(sessionID)
			a.statusMsg = fmt.Sprintf(a.tr("已切换 AI 权限：%s", "AI Permission: %s"), permissionShortLabel(pol, a.cfg.Locale == "en"))
			return nil
		}
	}
	if err := a.ai.mgr.UpdateSessionErr(sessionID, func(s *ai.Session) {
		s.Mode = ai.ModeAgent
		s.Approval = pol
	}); err != nil {
		a.notifySessionUpdateError(err)
		return err
	}
	a.reconcileRecoveredComposerForSession(sessionID)
	a.cfg.AI.DefaultApproval = string(pol)
	a.cfg.AI.DefaultApproval = a.cfg.AI.EffectiveApproval()
	a.persistSettings()
	a.statusMsg = fmt.Sprintf(a.tr("已切换 AI 权限：%s", "AI Permission: %s"), permissionShortLabel(pol, a.cfg.Locale == "en"))
	return nil
}

func (a *App) fetchModelsForActivePreset(preset config.AIProviderPreset) {
	if a.ai.fetchingModelsFor == preset.ID || a.winClosed.Load() {
		return
	}
	a.ai.fetchingModelsFor = preset.ID
	a.ai.fetchModelsErr = ""
	isOllama := strings.Contains(strings.ToLower(preset.BaseURL), "11434") || strings.Contains(strings.ToLower(preset.ID), "ollama")
	run := func() ([]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if isOllama {
			if list, err := ai.FetchOllamaModels(ctx, preset.BaseURL); err == nil && len(list) > 0 {
				return list, nil
			}
		}
		return ai.FetchOpenAIModels(ctx, preset)
	}
	if a.isHeadless() {
		list, err := run()
		a.ai.fetchingModelsFor = ""
		if err != nil {
			a.ai.fetchModelsErr = err.Error()
		} else {
			a.ai.fetchedModelsByID[preset.ID] = list
		}
		return
	}
	go func() {
		list, err := run()
		a.postUI(func() {
			a.ai.fetchingModelsFor = ""
			if err != nil {
				a.ai.fetchModelsErr = err.Error()
			} else {
				a.ai.fetchedModelsByID[preset.ID] = list
			}
		})
	}()
}

func permissionShortLabel(pol ai.ApprovalPolicy, en bool) string {
	switch pol {
	case ai.ApprovalAuto:
		if en {
			return "Auto"
		}
		return "自动放行"
	case ai.ApprovalBypass:
		if en {
			return "Bypass"
		}
		return "跳过确认"
	case ai.ApprovalReadOnly:
		if en {
			return "Don't Ask"
		}
		return "不询问"
	default:
		if en {
			return "Review"
		}
		return "缓冲审阅"
	}
}

func trailingAtToken(input string) (string, bool) {
	idx := strings.LastIndex(input, "@")
	if idx < 0 {
		return "", false
	}
	if idx > 0 {
		prev := input[idx-1]
		if prev != ' ' && prev != '\n' && prev != '\t' {
			return "", false
		}
	}
	rest := input[idx+1:]
	if strings.ContainsAny(rest, " \t\n\r") {
		return "", false
	}
	return rest, true
}

func stripTrailingAtToken(input string) string {
	if _, ok := trailingAtToken(input); !ok {
		return input
	}
	idx := strings.LastIndex(input, "@")
	return strings.TrimRight(input[:idx], " ")
}

func (a *App) restoreAICheckpoint(checkpointID string) {
	if a.eng == nil || checkpointID == "" {
		return
	}
	restored, err := a.eng.RestoreToCheckpoint(checkpointID)
	if err != nil {
		a.notifyToast(a.tr("回滚检查点失败", "Restore Checkpoint Failed"), err.Error(), "error")
		return
	}
	for _, abs := range restored {
		if tab, ok := a.tabs[abs]; ok && tab.doc != nil {
			a.scheduleLSPSync(tab.doc)
		}
	}
	a.requestFilesRefresh()
	a.refreshGit()
	if len(restored) == 0 {
		a.statusMsg = a.tr("该轮检查点之后无文件变更", "No file changes to restore")
		return
	}
	a.notifyToast(
		a.tr("已回到此轮对话前状态", "Restored Checkpoint"),
		fmt.Sprintf(a.tr("已还原 %d 个文件（保留你未保存的编辑）", "Restored %d file(s), preserving your unsaved edits"), len(restored)),
		"success",
	)
}

var aiCodeLinkRe = regexp.MustCompile(`^([A-Za-z0-9_./@-]+\.[A-Za-z0-9]+)(?::(\d+)(?::(\d+))?)?$`)

func (a *App) resolveAICodeLink(code string) (string, bool) {
	if a.foreignSchedulePreview() {
		return "", false
	}
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, " \t\n\r") || len(code) > 220 {
		return "", false
	}
	m := aiCodeLinkRe.FindStringSubmatch(code)
	if len(m) == 0 {
		return "", false
	}
	filePart := m[1]
	if a.eng == nil {
		return "", false
	}
	cleanPart := filepath.ToSlash(strings.TrimPrefix(filePart, "./"))
	// Match against indexed workspace files (exact relative path or "/suffix" path)
	// so dotted Go identifiers like `fmt.Println`, `ctx.Err`, or `a.ai.show` are never
	// mistakenly turned into clickable file links.
	for _, f := range a.files {
		relSlash := filepath.ToSlash(f.RelPath)
		if relSlash == cleanPart || strings.HasSuffix(relSlash, "/"+cleanPart) {
			target := relSlash
			if m[2] != "" {
				target += ":" + m[2]
				if m[3] != "" {
					target += ":" + m[3]
				}
			}
			return "gode-file://" + target, true
		}
	}
	// Fall back to explicit path check only when filePart contains a path separator
	// and actually exists on disk (e.g. files outside a.files walk cap).
	if strings.Contains(cleanPart, "/") {
		if abs, _, err := a.eng.ResolvePath(filePart); err == nil {
			if info, sErr := os.Stat(abs); sErr == nil && !info.IsDir() {
				return "gode-file://" + code, true
			}
		}
	}
	return "", false
}

func (a *App) openAIFileLink(raw string) {
	if a.foreignSchedulePreview() {
		return
	}
	if strings.HasPrefix(raw, "gode-file://") {
		raw = strings.TrimPrefix(raw, "gode-file://")
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return
	}
	parts := strings.Split(raw, ":")
	pathPart := parts[0]
	line := 1
	col := 1
	if len(parts) >= 2 {
		if n, err := strconv.Atoi(parts[1]); err == nil && n > 0 {
			line = n
		}
	}
	if len(parts) >= 3 {
		if n, err := strconv.Atoi(parts[2]); err == nil && n > 0 {
			col = n
		}
	}
	if a.eng == nil {
		return
	}
	if abs, _, err := a.eng.ResolvePath(pathPart); err == nil {
		a.navigateTo(abs, line, col)
		return
	}
	for _, f := range a.files {
		if f.RelPath == pathPart || strings.HasSuffix(f.RelPath, "/"+pathPart) {
			a.navigateTo(f.AbsPath, line, col)
			return
		}
	}
}

func clampAIChatFontSize(size float32) float32 {
	if size < config.MinAIChatFontSize {
		size = config.MinAIChatFontSize
	}
	if size > config.MaxAIChatFontSize {
		size = config.MaxAIChatFontSize
	}
	return float32(math.Round(float64(size)*2) / 2)
}

func (a *App) aiChatFontSize() float32 {
	return a.cfg.AI.EffectiveChatFontSize()
}

func (a *App) setAIChatFontSize(size float32) {
	clamped := clampAIChatFontSize(size)
	if a.cfg.AI.ChatFontSize == clamped {
		return
	}
	a.cfg.AI.ChatFontSize = clamped
	a.persistSettings()
	for _, other := range snapshotWindowApps() {
		if other != nil && other != a && other.cfgPath == a.cfgPath {
			other.postUI(func() {
				other.cfg.AI.ChatFontSize = clamped
			})
		}
	}
}

func assistantMessageCopyText(msg ai.Message) string {
	var parts []string
	for _, blk := range msg.Blocks {
		if blk.Type == "text" {
			if s := strings.TrimSpace(blk.Text); s != "" {
				parts = append(parts, s)
			}
		}
	}
	if len(parts) > 0 {
		out := strings.Join(parts, "\n\n")
		if msg.PlanProposal != nil && msg.PlanProposal.Source != ai.PlanSourceModePlan {
			if pc := strings.TrimSpace(msg.PlanProposal.Content); pc != "" && !strings.Contains(out, pc) {
				return out + "\n\n" + pc
			}
		}
		return out
	}
	if t := strings.TrimSpace(msg.Text); t != "" {
		return t
	}
	if msg.PlanProposal != nil {
		return strings.TrimSpace(msg.PlanProposal.Content)
	}
	return ""
}

func (a *App) aiCopyActionButton(c *ui.Context, p theme.Palette, btnKey, copyKey, text, label, tooltip, statusLabel string) {
	copied := a.ai.copiedMsgKey == copyKey && c.Now().Before(a.ai.copiedMsgUntil)
	if copied {
		c.After(a.ai.copiedMsgUntil.Sub(c.Now()))
	}
	btn := ui.Row(c.Key(btnKey)).Height(20).Padding(0, 5).Gap(3).
		AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer).
		Role(ui.RoleButton).Label(label).Tooltip(tooltip)
	if !copied {
		btn.Width(22).Center()
	}
	if btn.Hovered() {
		btn.Background(p.Hover)
	}
	btn.Children(func() {
		if copied {
			theme.DrawIcon(c, theme.IconCheck, 10.5, p.Success)
			ui.Text(c, a.tr("已复制", "Copied")).FontSize(10.5).TextColor(p.Success).SingleLine()
			return
		}
		fg := p.TextMuted
		if btn.Hovered() {
			fg = p.Text
		}
		theme.DrawIcon(c, theme.IconCopy, 11, fg)
	})
	if btn.Clicked() {
		c.WriteClipboard(text)
		a.ai.copiedMsgKey = copyKey
		a.ai.copiedMsgUntil = c.Now().Add(1500 * time.Millisecond)
		a.statusMsg = statusLabel
		c.Invalidate()
	}
}

func (a *App) ensureAIMarkdownOptions(c *ui.Context, p theme.Palette) *markdown.Options {
	chatFS := a.aiChatFontSize()
	sig := fmt.Sprintf("%s:%v:%.1f", p.ID, p.Dark, chatFS)
	if a.ai.mdOpts == nil {
		services := c.Services()
		a.ai.mdOpts = &markdown.Options{
			ShareSelection: true,
			WrapCode:       true,
			CodeLink: func(code string) (string, bool) {
				return a.resolveAICodeLink(code)
			},
			OnLink: func(dest string) {
				if strings.HasPrefix(dest, "gode-file://") {
					a.openAIFileLink(dest)
					return
				}
				if strings.HasPrefix(dest, "http://") || strings.HasPrefix(dest, "https://") {
					services.OpenURL(dest)
					return
				}
				a.openAIFileLink(dest)
			},
			CodeBlock: func(bc *ui.Context, b *markdown.CodeBlockView) {
				pal := a.activePalette(bc)
				ui.Column(bc.Key(fmt.Sprintf("ai-cb-%d", b.Index))).FillWidth().
					Radius(theme.RadiusTab).Background(pal.GroupBg).
					BorderWidth(1).BorderColor(pal.Border).Clip().Children(func() {
					ui.Row(bc).FillWidth().Height(26).Padding(0, 8).Gap(6).AlignItems(ui.Center).
						Background(pal.FrameBg.Alpha(0.55)).BorderWidth(0, 0, 1, 0).BorderColor(pal.Border).Unselectable().Children(func() {
						lang := b.Language
						if lang == "" {
							lang = a.tr("文本", "Text")
						}
						ui.Text(bc, lang).FontSize(10.5).Bold().TextColor(pal.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

						copyBtn := ui.Row(bc.Key("cb-copy")).Height(20).Padding(0, 6).Gap(3).AlignItems(ui.Center).
							Radius(4).Cursor(ui.CursorPointer)
						if copyBtn.Hovered() {
							copyBtn.Background(pal.Hover)
						}
						copyBtn.Children(func() {
							theme.DrawIcon(bc, theme.IconCopy, 10, pal.TextMuted)
							ui.Text(bc, a.tr("复制", "Copy")).FontSize(10.5).TextColor(pal.TextMuted).SingleLine()
						})
						if copyBtn.Clicked() {
							bc.WriteClipboard(b.Code())
							a.statusMsg = a.tr("已复制代码块", "Copied code block")
						}

						if !b.Open && a.ai.popover != "schedules" {
							a.chatBlockAction(bc, pal, b)
						}
					})
					ui.Box(bc).FillWidth().Padding(6, 8).Children(func() {
						b.Body(bc)
					})
				})
			},
		}
	}
	if a.ai.mdThemeSig != sig {
		a.ai.mdOpts.Theme = buildMarkdownTheme(p, chatFS)
		a.ai.mdOpts.Theme.InlineCodeSize = .94
		a.ai.mdOpts.Theme.CodeBackground = p.GroupBg.Mix(p.Text, .055)
		a.ai.mdOpts.Theme.BlockSpacing = .9
		a.enableMermaid(a.ai.mdOpts, p)
		a.ai.mdThemeSig = sig
	}
	return a.ai.mdOpts
}

// aiSidebarView renders the right-docked native AI Agent Island (v2 design).
func (a *App) aiSidebarView(c *ui.Context, p theme.Palette) {
	if v := a.ai.voice; v != nil && (v.session != a.ai.activeID || a.ai.popover == "schedules" || a.ai.popover == "schedule-import") {
		a.cancelVoice()
	}
	if a.ai.mgr == nil {
		a.initAI()
	}
	if a.ai.popover == "schedule-import" {
		a.scheduleImportView(c, p)
		return
	}
	if a.ai.popover == "schedules" {
		a.aiSchedulePanel(c, p)
		return
	}
	a.ensureActiveAISession()
	sess, running, _, ok := a.ai.mgr.SnapshotSession(a.ai.activeID)
	if !ok {
		return
	}
	queuedItems := a.ai.mgr.QueuedPrompts(sess.ID)
	pending := a.ai.mgr.PendingApproval(sess.ID)
	pendingQ := a.ai.mgr.PendingQuestion(sess.ID)
	failure := a.latestCommandFailure(sess)
	backend := a.ai.mgr.Backend(sess.BackendID)
	if sess.BackendKind == ai.BackendClaudeCLI {
		a.probeClaudeCLIAsync(false)
	}
	var caps ai.BackendCapabilities
	backendName := sess.BackendID
	if backend != nil {
		caps = backend.Capabilities()
		backendName = backend.Name()
	}
	reviews := a.eng.AgentEditedReviewsForSession(sess.ID)
	sendGuard := a.evaluateAISessionSendGuard(sess)
	var suggestions []ai.FollowUpSuggestion
	var generatingSuggestions bool
	if !running && !sendGuard.blocked && failure == nil && pending == nil && pendingQ == nil && a.ai.input == "" && len(a.ai.attachments) == 0 &&
		a.ai.filePick == nil && a.ai.voice == nil && a.ai.contextLoad == nil && a.ai.renamingID == "" {
		suggestions, generatingSuggestions = a.aiFollowUpSuggestions(sess, reviews)
	}

	// Scoped shortcuts for Sticky Approval Card / Question Card when visible!
	if a.hasBlockingModal() {
		// Modal controls own Enter and Escape.
	} else if a.ai.voice != nil && c.Shortcut(0, ui.KeyEscape) {
		a.cancelVoice()
	} else if (pending != nil || pendingQ != nil) && a.ai.popover != "" {
		// Any open popover (e.g. /mcp, /slash) owns Escape without dismissing
		// the underlying approval or question card, and suppresses ⌘↵ approval.
		if c.Shortcut(0, ui.KeyEscape) {
			if a.ai.popover == "slash" || (a.ai.popover == "at" && a.ai.atFromTyping) {
				a.ai.dismissedInlinePop = a.ai.input
			}
			a.ai.popover = ""
			a.ai.atFromTyping = false
		}
	} else if pending != nil {
		if c.Shortcut(ui.Cmd, ui.KeyEnter) && a.ai.commands.checkingID != pending.ID && (pending.Command == nil || pending.Command.Complete()) {
			a.allowChatCommand(pending, ai.DecisionAllowOnce, false)
			a.publishWindowAttentionToHub()
		}
		if c.Shortcut(0, ui.KeyEscape) {
			a.ai.mgr.ResolveApprovalRequest(pending, ai.DecisionDeny)
			a.publishWindowAttentionToHub()
		}
	} else if pendingQ != nil {
		if c.Shortcut(0, ui.KeyEscape) {
			a.clearQuestionDraft(pendingQ.ID)
			a.ai.mgr.ResolveQuestionRequest(sess.ID, pendingQ.ID, "")
			a.publishWindowAttentionToHub()
		}
	} else if a.ai.popover != "" && c.Shortcut(0, ui.KeyEscape) {
		if a.ai.popover == "slash" || (a.ai.popover == "at" && a.ai.atFromTyping) {
			a.ai.dismissedInlinePop = a.ai.input
		}
		a.ai.popover = ""
		a.ai.atFromTyping = false
	}

	ui.Box(c.Key("ai-island-card")).Fill().Radius(theme.RadiusIsland).Background(p.CardBg).
		BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
		ui.Column(c).Fill().Children(func() {
			// 1. Single Clean Header Bar (38px): [✨ Session Title ▾] .... [● Backend ▾] [+ ⚙ ×]
			a.aiHeaderBar(c, p, sess, backendName, running)
			a.aiReturnToParentBar(c, p)
			a.aiScheduleRunningBar(c, p)

			pinnedPlanMsg, _, hasPinnedPlan := pinnedProgressMessage(sess, running)

			// 2. Scrollable Message Stream (or Empty State Launchpad)
			a.aiConversationStreamOpts(c, p, sess, running, hasPinnedPlan)

			// 3. Sticky Pending Approval Card (pinned above Review Tray & Composer!)
			if pending != nil {
				a.aiStickyApprovalCard(c, p, pending)
			} else if pendingQ == nil && failure != nil {
				a.aiCommandFailure(c, p, sess, failure, running)
			}

			// 4. Interactive AskUserQuestion Card (pinned above Composer!)
			if pendingQ != nil {
				a.aiPendingQuestionCard(c, p, pendingQ)
			}

			// 5. Pinned Task Checklist Card (Claude Desktop style: fixed right
			//    above the composer for the active/latest turn so long outputs
			//    never scroll it out of view; older turns stay inline in history).
			if hasPinnedPlan {
				a.aiPinnedProgressCard(c, p, pinnedPlanMsg, running)
			}
			// Live activity stays visible even when the transcript is scrolled up.
			if running {
				var last ai.Message
				if n := len(sess.Messages); n > 0 && sess.Messages[n-1].Role == "assistant" {
					last = sess.Messages[n-1]
				}
				hasLivePlan := hasPinnedPlan && len(pinnedPlanMsg.PlanSteps) > 0
				if len(last.BackgroundTasks) > 0 || (last.RecoveryReason != "" || !hasLivePlan) && pending == nil && pendingQ == nil {
					a.aiTurnActivity(c, p, last)
				}
			}

			// 6. Collapsible 1-line Review Tray (collapsed by default!)
			if len(reviews) > 0 {
				a.aiReviewTray(c, p, sess.ID, reviews)
			}

			// 7. Pending Follow-Up Stack (Claude Code style: add without interrupting,
			//    inspect every pending message, edit/recall with ↑ or button, or remove)
			if len(queuedItems) > 0 {
				a.aiQueuedPromptsStrip(c, p, sess.ID, queuedItems)
			}

			// 8. Auto-suggested Delve Paused Debug Context chip (Gode signature!)
			if dbgAtt := a.buildDebugContextAttachment(); dbgAtt != nil && !a.hasAIAttachmentKind("debug_state") {
				ui.Row(c.Key("ai-dbg-suggest")).FillWidth().Padding(5, 10).Gap(6).AlignItems(ui.Center).
					Background(p.Accent.Alpha(0.08)).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
					theme.DrawIcon(c, theme.IconDebug, 11, p.Accent)
					ui.Textf(c, a.tr("调试已暂停在 %s", "Paused at %s"), dbgAtt.Label).
						FontSize(10.5).TextColor(p.TextMuted).Grow(1).SingleLine().Ellipsis("…")
					addBtn := ui.Row(c.Key("ai-dbg-attach")).Height(20).Padding(0, 7).AlignItems(ui.Center).
						Radius(4).Background(p.Accent.Alpha(0.16)).Cursor(ui.CursorPointer)
					if addBtn.Hovered() {
						addBtn.Background(p.Accent.Alpha(0.26))
					}
					addBtn.Children(func() {
						ui.Text(c, a.tr("+ 附上调用栈与变量", "+ Attach Stack & Locals")).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
					})
					if addBtn.Clicked() {
						a.addAIAttachment(*dbgAtt)
					}
				})
			}

			// 9. Smart Next-Turn Follow-Up Suggestions Strip (above composer when idle & empty)
			if len(suggestions) > 0 && sess.ID == a.ai.activeID {
				a.aiFollowUpBar(c, p, sess, suggestions, generatingSuggestions)
			}

			a.chatGrantBar(c, p, sess.ID)
			// Separate pendingDeliveries manual-confirm bar (strictly isolated from queuedPrompts)
			a.aiPendingDeliveriesBar(c, p, sess.ID)
			// 10. Composer Card (Chips + TextArea + / @ 🖼 Settings ⚡ Scope · MCP · Context% · Send/Stop)
			a.aiComposerView(c, p, sess, running, pending != nil || pendingQ != nil, sendGuard, caps, suggestions)
		})

		// Floating Popovers inside the AI Island (Conversation List / Backend / Session Settings / Slash / @ Context / Scope / MCP)
		switch a.ai.popover {
		case "sessions":
			a.aiSessionsPopover(c, p, sess)
		case "backend":
			a.aiBackendPopover(c, p, sess)
		case "settings":
			a.aiSessionSettingsPopover(c, p, sess, caps)
		case "slash":
			a.aiSlashPopover(c, p, sess)
		case "at":
			a.aiAtContextPopover(c, p)
		case "scope":
			a.aiScopePopover(c, p, sess)
		case "context":
			a.aiContextPopover(c, p, sess, running, pending != nil || pendingQ != nil)
		case "mcp":
			a.aiMCPPopover(c, p, sess)
		}
	})
}

func (a *App) aiHeaderBar(c *ui.Context, p theme.Palette, sess ai.Session, backendName string, running bool) {
	rightPad := float32(8)
	if tbRight := c.TitleBar().Right; tbRight > 0 {
		rightPad += tbRight
	}
	available := a.ai.width - rightPad
	ui.Row(c.Key("ai-header")).FillWidth().Height(theme.TopBarHeight).Shrink(0).Padding(0, rightPad, 0, 8).Gap(3).
		AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		// Left: Clickable Session Title opening Conversation List Popover
		titleBtn := ui.Row(c.Key("ai-sessions-trigger")).Height(26).Padding(0, 4).Gap(4).
			AlignItems(ui.Center).Grow(1).MinWidth(0).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Tooltip(sess.Title)
		if a.ai.popover == "sessions" {
			titleBtn.Background(p.Selected)
		} else if titleBtn.Hovered() {
			titleBtn.Background(p.Hover)
		}
		titleBtn.Children(func() {
			if running {
				loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
			} else if available >= 340 {
				theme.DrawIcon(c, theme.IconAI, 13, p.AIViolet)
			}
			title := sess.Title
			if strings.TrimSpace(title) == "" {
				title = a.tr("新对话", "New Chat")
			}
			ui.Text(c, title).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			theme.DrawIcon(c, theme.IconChevD, 9.5, p.TextDim)
		})
		titleBtn.ContextMenu(func(m *ui.Menu) {
			if m.Item(a.tr("重命名对话", "Rename conversation")).Chosen() {
				a.beginAIRename(sess.WorkspaceRoot, sess.ID, sess.Title)
			}
		})
		if titleBtn.Clicked() {
			if a.ai.popover == "sessions" {
				a.ai.popover = ""
			} else {
				a.ai.popover = "sessions"
				a.ai.sessionsDirty.Store(true)
				a.ai.renamingID = ""
				a.ai.deleteConfirmID = ""
			}
		}

		if wincIconBtn(c, p, "ai-rename-title", theme.IconRename, 22, false, false, a.tr("重命名对话", "Rename conversation")) {
			a.beginAIRename(sess.WorkspaceRoot, sess.ID, sess.Title)
		}

		// Compact Backend Switcher Pill (separate from Model/Effort/Permission so header stays minimal!)
		bBtn := ui.Row(c.Key("ai-backend-trigger")).Height(22).Padding(0, 7).Gap(4).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Shrink(0).Cursor(ui.CursorPointer).
			Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).
			Tooltip(a.tr("切换 AI 后端 (CLI / 直连 API)", "Switch AI Backend (CLI / Direct API)"))
		if a.ai.popover == "backend" {
			bBtn.Background(p.Selected).BorderColor(p.AIViolet.Alpha(0.5))
		} else if bBtn.Hovered() {
			bBtn.Background(p.Hover)
		}
		bBtn.Children(func() {
			dotCol := p.Success
			if sess.BackendKind == ai.BackendClaudeCLI && a.ai.claudeChecked && !a.ai.claudeStatus.Installed {
				dotCol = p.Warning
			}
			ui.Box(c).Width(5.5).Height(5.5).Radius(3).Background(dotCol).Shrink(0)
			ui.Text(c, shortBackendName(backendName)).FontSize(10.5).Bold().TextColor(p.Text).MaxWidth(60).SingleLine().Ellipsis("…")
			theme.DrawIcon(c, theme.IconChevD, 8, p.TextDim)
		})
		if bBtn.Clicked() {
			if a.ai.popover == "backend" {
				a.ai.popover = ""
			} else {
				a.ai.popover = "backend"
				a.probeLocalCLIsAsync(false)
			}
		}

		scheduleLabel := a.tr("定时任务", "Tasks")
		var schedules bool
		if available < 435 {
			schedules = wincIconBtn(c, p, "ai-schedules-trigger", theme.IconSchedule, 24, false, false, scheduleLabel)
		} else {
			schedules = wincPillBtn(c, p, "ai-schedules-trigger", scheduleLabel, false)
		}
		if schedules {
			a.showSchedulePage("")
			a.scheduleStatusChanged(a.workspaceScheduleStore())
			a.ai.popover = "schedules"
		}
		// Right action cluster: New (+), Font Size (Aa on >=340px), Settings (⚙), Close (×)
		if wincIconBtn(c, p, "ai-new-chat", theme.IconPlus, 24, false, false, a.tr("新建对话", "New Conversation")) {
			a.newAIDraftSession()
			a.ai.composer.Focus(c)
		}
		if available >= 340 {
			chatFS := a.aiChatFontSize()
			fsTip := fmt.Sprintf(a.tr("调整对话字号 (当前 %.1f px)", "Chat Font Size (%.1f px)"), chatFS)
			fsBtn := ui.Row(c.Key("ai-font-size")).Width(24).Height(24).Shrink(0).Center().
				Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Role(ui.RoleButton).Label(a.tr("调整对话字号", "Chat Font Size")).Tooltip(fsTip)
			if fsBtn.Hovered() {
				fsBtn.Background(p.Hover)
			}
			fsBtn.Children(func() {
				fg := p.TextMuted
				if chatFS != config.DefaultAIChatFontSize {
					fg = p.AIViolet
				} else if fsBtn.Hovered() {
					fg = p.Text
				}
				ui.Text(c, "Aa").FontSize(10.5).Bold().TextColor(fg).SingleLine()
			})
			fsBtn.Menu(func(m *ui.Menu) {
				if m.Item(a.tr("增大字号 (A+)", "Increase Font Size (A+)")).Disabled(chatFS >= config.MaxAIChatFontSize).Chosen() {
					a.setAIChatFontSize(chatFS + 1)
				}
				if m.Item(a.tr("减小字号 (A-)", "Decrease Font Size (A-)")).Disabled(chatFS <= config.MinAIChatFontSize).Chosen() {
					a.setAIChatFontSize(chatFS - 1)
				}
				if m.Item(fmt.Sprintf(a.tr("重置默认 (%.1f px)", "Reset Default (%.1f px)"), config.DefaultAIChatFontSize)).
					Disabled(chatFS == config.DefaultAIChatFontSize).Chosen() {
					a.setAIChatFontSize(config.DefaultAIChatFontSize)
				}
				m.Separator()
				for _, preset := range []float32{11, 12.5, 14, 16, 18, 20} {
					lbl := fmt.Sprintf("%.1f px", preset)
					if preset == float32(int(preset)) {
						lbl = fmt.Sprintf("%.0f px", preset)
					}
					if preset == config.DefaultAIChatFontSize {
						lbl += a.tr(" (默认)", " (Default)")
					}
					if m.Item(lbl).Checked(chatFS == preset).Chosen() {
						a.setAIChatFontSize(preset)
					}
				}
			})
		}
		if wincIconBtn(c, p, "ai-open-settings", theme.IconGear, 24, false, false, a.tr("AI 与 MCP 设置", "AI & MCP Settings")) {
			a.ai.popover = ""
			a.openSettings("mcp")
		}
		if wincIconBtn(c, p, "ai-close-panel", theme.IconClose, 24, false, false, a.tr("关闭 AI 侧栏", "Close AI Sidebar")) {
			a.toggleAISidebar(c)
		}
	})
}

func shortBackendName(name string) string {
	switch {
	case strings.Contains(name, "Claude") || name == "claude_cli":
		return "Claude"
	case strings.Contains(name, "Antigravity") || name == "acp:antigravity":
		return "Antigravity"
	case strings.Contains(name, "Cursor") || name == "acp:cursor":
		return "Cursor"
	case strings.Contains(name, "Codex") || name == "acp:codex-acp":
		return "Codex"
	case strings.Contains(name, "OpenCode") || name == "acp:opencode":
		return "OpenCode"
	case strings.Contains(name, "Gemini") || name == "acp:gemini":
		return "Gemini"
	case strings.Contains(name, "OpenAI") || name == "openai":
		return "OpenAI"
	case strings.Contains(name, "Ollama") || name == "ollama":
		return "Ollama"
	default:
		clean := strings.TrimPrefix(name, "acp:")
		clean = strings.TrimSuffix(clean, " (ACP)")
		if r := []rune(clean); len(r) > 12 {
			return string(r[:12]) + "…"
		}
		return clean
	}
}

func shortBackendLabel(name, model string) string {
	short := shortBackendName(name)
	model = strings.TrimSpace(model)
	if model == "" {
		return short + " · 默认"
	}
	return short + " · " + model
}

func shortModelDisplay(models []ai.ModelOption, modelID string) string {
	m := strings.TrimSpace(modelID)
	if m == "" {
		if len(models) > 0 && models[0].ID == "" {
			lbl := models[0].Label
			if strings.HasPrefix(lbl, "默认 (") && strings.HasSuffix(lbl, ")") {
				inner := strings.TrimSuffix(strings.TrimPrefix(lbl, "默认 ("), ")")
				if inner != "" && inner != "CLI 托管" && inner != "ACP 托管" {
					return inner
				}
			}
		}
		return "默认"
	}
	for _, opt := range models {
		if strings.EqualFold(opt.ID, m) {
			return opt.Label
		}
	}
	for _, opt := range models {
		if opt.ID != "" && strings.EqualFold(opt.ResolvedID, m) {
			return opt.Label
		}
	}
	return m
}

func (a *App) aiConversationStream(c *ui.Context, p theme.Palette, sess ai.Session, running bool) {
	a.aiConversationStreamOpts(c, p, sess, running, false)
}

func (a *App) aiConversationStreamOpts(c *ui.Context, p theme.Palette, sess ai.Session, running, pinLatestPlan bool) {
	mdOpts := a.ensureAIMarkdownOptions(c, p)
	state := a.activeAIStreamScroll()
	key := "ai-chat-scroll"
	if a.ai.popover == "schedules" && a.ai.schedules.page == "transcript" {
		key = "ai-scheduled-chat-scroll"
	}

	// Track sticky-bottom auto-scroll using MyGo's post-layout clamp with a
	// finite sentinel offset, which pins flush to the exact bottom on the very
	// same frame without 1-frame MaxY drift or math.MaxFloat32 cancellation.
	if state.lastScrollSess != sess.ID {
		state.lastScrollSess = sess.ID
		state.pinToBottom()
	}

	curY := state.scroll.Y
	curMaxY := state.scroll.MaxY
	if state.anchorHold {
		// Same-frame rebuild passes (after a click consumes input) run before
		// layoutTree updates state.scroll.MaxY. Keep stickyBottom paused until
		// layout reflects the toggled height or the scroll position changes.
		if curMaxY != state.anchorHoldMaxY || curY != state.anchorY {
			state.anchorHold = false
		}
	}
	if !state.anchorHold {
		state.anchorY = min(max(curY, 0), max(curMaxY, 0))
	}
	distFromBottom := curMaxY - curY
	if !state.forceBottom && !state.anchorHold {
		if curMaxY <= 0 {
			state.stickyBottom = true
		} else if state.stickyBottom {
			// At the end of the previous frame, stickyBottom pinned Y == MaxY.
			// Any gap now means the user scrolled upward between frames.
			if distFromBottom > 12 {
				state.stickyBottom = false
			}
		} else if distFromBottom <= 24 {
			state.stickyBottom = true
		}
	}
	if state.stickyBottom {
		state.scroll.Y = aiScrollBottomSentinel
		state.forceBottom = false
	}

	ui.Box(c.Key(key + "-wrap")).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Scroll(c.Key(key)).Fill().TrackScroll(&state.scroll).Children(func() {
			ui.Column(c.Key(key+"-content")).FillWidth().Padding(16, 16, 18, 16).Gap(16).Selectable().Children(func() {
				if len(sess.Messages) == 0 {
					a.aiEmptyLaunchpad(c, p, sess)
					if a.ai.popover != "schedules" {
						a.aiDelegationStripView(c, p, sess.ID)
					}
					return
				}
				for i, msg := range sess.Messages {
					if msg.Role == "user" {
						a.aiUserMessageCard(c, p, msg, i)
					} else {
						if i == len(sess.Messages)-1 && len(msg.PlanSteps) == 0 {
							msg.PlanSteps = sess.PlanSteps
							if msg.PlanIntro == "" {
								msg.PlanIntro = sess.PlanIntro
							}
						}
						suppressProgress := pinLatestPlan && i == len(sess.Messages)-1
						a.aiAssistantMessageCard(c, p, sess, msg, i, running, running && i == len(sess.Messages)-1, suppressProgress, mdOpts)
						if msg.Done && msg.Error == "" && msg.ScheduleProposal != nil && a.ai.popover != "schedules" {
							a.aiScheduleProposalCard(c, p, sess, msg)
						}
					}
				}
				if a.ai.popover != "schedules" {
					a.aiDelegationStripView(c, p, sess.ID)
				}
			})
		})

		if !state.stickyBottom && curMaxY > 0 && distFromBottom > 48 {
			jumpBtn := ui.Row(c.Key(key+"-jump-bottom")).Absolute().Bottom(10).Right(12).ZIndex(10).
				Height(24).Padding(0, 9).Gap(4).AlignItems(ui.Center).Radius(12).
				Background(p.PopupBg.Alpha(0.94)).BorderWidth(1).BorderColor(p.PopupBorder).
				Shadow(0, 3, 10, 0, ui.RGBA(0, 0, 0, 0.22)).Cursor(ui.CursorPointer).
				Role(ui.RoleButton).Label(a.tr("回到底部", "Jump to bottom")).Unselectable()
			if jumpBtn.Hovered() {
				jumpBtn.Background(p.Hover).BorderColor(p.AIViolet.Alpha(0.6))
			}
			jumpBtn.Children(func() {
				theme.DrawIcon(c, theme.IconChevD, 9.5, p.AIViolet)
				ui.Text(c, a.tr("回到底部", "Bottom")).FontSize(10.5).Bold().TextColor(p.Text).SingleLine()
			})
			if jumpBtn.Clicked() {
				state.pinToBottom()
				state.scroll.Y = aiScrollBottomSentinel
			}
		}
	})
}

func (a *App) aiEmptyLaunchpad(c *ui.Context, p theme.Palette, sess ai.Session) {
	ui.Column(c.Key("ai-empty-launchpad")).FillWidth().Padding(16, 4, 8, 4).Gap(12).Unselectable().Children(func() {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 16, p.AIViolet)
				ui.Text(c, a.tr("Gode 原生 AI Agent", "Gode Native AI Agent")).FontSize(14).Bold().TextColor(p.Text)
			})
			ui.Text(c, a.tr(
				"直接读取工作区缓冲区、gopls 类型诊断、Delve 断点状态与 go test，改动均受每轮快照保护。",
				"Reads live editor buffers, gopls diagnostics, Delve debug state, and go test directly—protected by per-turn checkpoints.",
			)).FontSize(11.5).TextColor(p.TextMuted).Wrap()
		})

		starterCard := func(key, title, desc string, onClick func()) {
			card := ui.Column(c.Key("ai-starter-"+key)).FillWidth().Padding(9, 10).Gap(2).
				Radius(theme.RadiusTab).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
			if card.Hovered() {
				card.Background(p.Hover).BorderColor(p.AIViolet.Alpha(0.45))
			}
			card.Children(func() {
				ui.Text(c, title).FontSize(12).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
				ui.Text(c, desc).FontSize(11).TextColor(p.TextMuted).Wrap()
			})
			if card.Clicked() {
				onClick()
			}
		}

		if tab := a.currentTab(); tab != nil && tab.doc != nil {
			rel := tab.doc.RelPath
			starterCard("explain-file",
				fmt.Sprintf(a.tr("解析当前文件 %s", "Explain %s"), filepath.Base(rel)),
				a.tr("梳理核心结构体、调用链与潜在边界问题", "Trace structs, call flow, and potential edge cases"),
				func() {
					a.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: rel, Path: rel})
					a.setComposerTextProgrammatic(fmt.Sprintf(a.tr("请阅读 %s 并简要说明它的核心职责与关键调用链路。", "Read %s and summarize its responsibilities and call flow."), rel), ComposerEditProgram)
					a.submitAIComposer()
				})
		}

		if rep := a.eng.LastTestReport(); rep != nil && rep.Failed > 0 {
			starterCard("fix-tests",
				fmt.Sprintf(a.tr("修复 %d 个失败的 Go 测试", "Fix %d Failing Go Tests"), rep.Failed),
				a.tr("附上失败日志并定位根因，修改后重跑验证", "Attach failing test logs, fix root cause, and re-run"),
				func() {
					if att := a.buildFailingTestsAttachment(); att != nil {
						a.addAIAttachment(*att)
					}
					a.setComposerTextProgrammatic(a.tr("请分析附带的失败测试用例，定位根因并在编辑缓冲区修复，最后重新运行测试验证。", "Diagnose the failing tests, fix the root cause in live buffers, and re-run go test."), ComposerEditProgram)
					a.submitAIComposer()
				})
		} else {
			starterCard("check-diags",
				a.tr("检查当前工作区编译错误与诊断", "Inspect Workspace Diagnostics"),
				a.tr("结合 gopls 实时诊断定位并修复问题", "Use live gopls diagnostics to identify and fix issues"),
				func() {
					if att := a.buildDiagnosticsAttachment(); att != nil {
						a.addAIAttachment(*att)
					}
					a.setComposerTextProgrammatic(a.tr("请检查当前工作区的 LSP 诊断和 Git 未提交修改，指出潜在问题并给出修复建议。", "Inspect current LSP diagnostics and uncommitted Git changes, then highlight issues."), ComposerEditProgram)
					a.submitAIComposer()
				})
		}

		if a.eng.IsMultiRoot() {
			starterCard("multi-root",
				fmt.Sprintf(a.tr("跨多根目录工作区分析 (%d 个项目)", "Cross-Root Analysis (%d folders)"), len(a.eng.WorkspaceRoots())),
				a.tr("列出已挂载的根目录依赖关系与调用路径", "Inspect relationships across all mounted workspace roots"),
				func() {
					a.setComposerTextProgrammatic(a.tr("请先查看 workspace_roots，并简要总结当前多根目录工作区各项目的结构与关联。", "Inspect workspace_roots and summarize how the mounted projects relate to each other."), ComposerEditProgram)
					a.submitAIComposer()
				})
		}

		starterCard("import-history",
			a.tr("导入本机历史对话 (Claude / Codex)", "Import Local History (Claude / Codex)"),
			a.tr("按当前项目或全部项目导入 ~/.claude 与 ~/.codex 对话记录", "Import conversations by project from ~/.claude and ~/.codex"),
			func() {
				a.openAIImportHistoryModal()
			})
		_ = sess
	})
}

func (a *App) aiUserMessageCard(c *ui.Context, p theme.Palette, msg ai.Message, idx int) {
	chatFS := a.aiChatFontSize()
	ui.Column(c.Key(fmt.Sprintf("ai-user-%s-%d", msg.ID, idx))).FillWidth().AlignItems(ui.End).Gap(2).Children(func() {
		ui.Column(c.Key("bubble")).MaxWidthPercent(88).MinWidth(0).Padding(10, 14).Gap(6).
			Radius(13).Background(p.GroupBg.Mix(p.Text, .035)).Children(func() {
			if len(msg.Attachments) > 0 {
				ui.Row(c).FillWidth().Wrap().Gap(4).Unselectable().Children(func() {
					for aiIdx, att := range msg.Attachments {
						if att.Kind == "image" {
							a.chatImageTile(c, p, fmt.Sprintf("sent-image-%d", aiIdx), att, false)
							continue
						}
						ui.Row(c.Key(fmt.Sprintf("um-att-%d", aiIdx))).Height(18).MaxWidthPercent(100).Padding(0, 6).Gap(3).AlignItems(ui.Center).
							Radius(4).Background(p.AIViolet.Alpha(0.12)).Children(func() {
							if att.Kind == "dir" {
								theme.DrawIcon(c, theme.IconFolder, 10, p.AIViolet)
							}
							ui.Text(c, "@"+a.fileAttachmentLabel(att)).FontSize(10).TextColor(p.AIViolet).
								SingleLine().Ellipsis("…").MinWidth(0).MaxWidth(232).Tooltip(att.Path)
						})
					}
				})
			}
			if msg.Text != "" {
				ui.Text(c, msg.Text).FontSize(chatFS).LineHeight(1.5).TextColor(p.Text).Wrap()
			}
		})

		// Footer actions: one-click Copy + Pre-Turn Checkpoint Restore ("↺ 回到此处")
		hasCopy := strings.TrimSpace(msg.Text) != ""
		hasRestore := a.ai.popover != "schedules" && msg.CheckpointID != "" && a.eng != nil && a.eng.HasCheckpoint(msg.CheckpointID)
		if hasCopy || hasRestore {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Unselectable().Children(func() {
				ui.Box(c).Grow(1)
				if hasCopy {
					a.aiCopyActionButton(c, p,
						fmt.Sprintf("ai-user-copy-%s-%d", msg.ID, idx),
						fmt.Sprintf("user:%s:%d", msg.ID, idx),
						msg.Text,
						a.tr("复制消息", "Copy message"),
						a.tr("复制此条消息", "Copy message"),
						a.tr("已复制消息", "Copied message"),
					)
				}
				if hasRestore {
					btn := ui.Row(c.Key("ai-restore-"+msg.CheckpointID)).Height(20).Padding(0, 6).Gap(3).
						AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
					if btn.Hovered() {
						btn.Background(p.Hover)
					}
					btn.Children(func() {
						theme.DrawIcon(c, theme.IconUndo, 10, p.TextMuted)
						ui.Text(c, a.tr("回到此处", "Restore")).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
					})
					if btn.Clicked() {
						a.restoreAICheckpoint(msg.CheckpointID)
					}
				}
			})
		}
	})
}

func (a *App) aiAssistantMessageCard(c *ui.Context, p theme.Palette, sess ai.Session, msg ai.Message, msgIdx int, sessRunning, isStreaming, suppressProgress bool, mdOpts *markdown.Options) {
	ui.Column(c.Key(fmt.Sprintf("ai-asst-%s-%d", msg.ID, msgIdx))).FillWidth().Gap(14).Children(func() {
		hasProgress := len(msg.PlanSteps) > 0 || len(msg.Subagents) > 0
		progress := hasProgress && !suppressProgress
		hasPlanCard := msg.PlanProposal != nil && strings.TrimSpace(msg.PlanProposal.Content) != ""
		suppressPromotedText := hasPlanCard && msg.PlanProposal.Source == ai.PlanSourceModePlan
		blocks := msg.Blocks
		if msg.Text != "" && !slices.ContainsFunc(blocks, func(b ai.ContentBlock) bool { return b.Type == "text" && b.Text != "" }) {
			blocks = append(slices.Clone(blocks), ai.ContentBlock{Type: "text", Text: msg.Text})
		}
		if len(msg.PlanSteps) > 0 || hasPlanCard {
			blocks = visibleProgressBlocks(blocks, len(msg.PlanSteps) > 0, hasPlanCard)
		}
		segs := groupAssistantBlocks(blocks)
		const planAt = 0
		for i, seg := range segs {
			if progress && i == planAt {
				a.agentProgressCard(c, p, msg, isStreaming)
			}
			switch seg.kind {
			case "thinking":
				key := fmt.Sprintf("%s-%s-%d-th-%d", sess.ID, msg.ID, msgIdx, seg.blockIdx)
				a.aiThinkingAccordion(c, p, key, seg.block, isStreaming && !msg.Done && i == len(segs)-1)
			case "tool":
				key := fmt.Sprintf("%s-%s-%d-tl-%s", sess.ID, msg.ID, msgIdx, activityToolKey(seg.tools[0].Tool, seg.blockIdx))
				a.aiToolActivity(c, p, key, seg.tools, isStreaming && !msg.Done)
			case "text":
				if suppressPromotedText {
					continue
				}
				if strings.TrimSpace(seg.block.Text) != "" {
					blkKey := fmt.Sprintf("ai-md-%s-%d", msg.ID, seg.blockIdx)
					// Same tree slot for Stream -> View transition per MyGo docs!
					if msg.Done || i < len(segs)-1 {
						markdown.View(c.Key(blkKey), seg.block.Text, mdOpts).FillWidth()
					} else {
						markdown.Stream(c.Key(blkKey), seg.block.Text, mdOpts).FillWidth()
					}
				}
			}
		}

		if hasPlanCard {
			a.aiPlanProposalCard(c, p, sess, msg, sessRunning, mdOpts)
		}
		if progress && planAt == len(segs) {
			a.agentProgressCard(c, p, msg, isStreaming)
		}
		if isStreaming && !hasProgress && !hasPlanCard && len(segs) == 0 && msg.Error == "" {
			ui.Row(c.Key("ai-thinking-init")).Gap(6).AlignItems(ui.Center).Padding(2, 2).Unselectable().Children(func() {
				activityDots(c, p)
				ui.Text(c, a.tr("正在思考并连接工具…", "Thinking…")).FontSize(a.aiChatFontSize()).TextColor(p.TextMuted)
			})
		}

		if msg.Error != "" {
			errFS := max(float32(10), a.aiChatFontSize()-1.5)
			ui.Row(c.Key("ai-msg-err")).FillWidth().Padding(7, 9).Gap(6).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.Error.Alpha(0.12)).BorderWidth(1).BorderColor(p.Error.Alpha(0.35)).Children(func() {
				theme.DrawIcon(c, theme.IconErrorCircle, 12, p.Error)
				ui.Text(c, msg.Error).FontSize(errFS).TextColor(p.Error).Grow(1).Wrap()
			})
		}

		if msg.Done && !suppressPromotedText {
			if copyText := assistantMessageCopyText(msg); copyText != "" {
				ui.Row(c.Key(fmt.Sprintf("ai-asst-actions-%s-%d", msg.ID, msgIdx))).FillWidth().AlignItems(ui.Center).Gap(4).Unselectable().Children(func() {
					a.aiCopyActionButton(c, p,
						fmt.Sprintf("ai-asst-copy-%s-%d", msg.ID, msgIdx),
						fmt.Sprintf("asst:%s:%d", msg.ID, msgIdx),
						copyText,
						a.tr("复制回复", "Copy reply"),
						a.tr("复制整条回复 (Markdown)", "Copy full reply (Markdown)"),
						a.tr("已复制 AI 回复", "Copied AI reply"),
					)
					if !sessRunning && msgIdx == len(sess.Messages)-1 && msg.Error == "" && a.ai.popover != "schedules" {
						ui.Text(c, a.tr("本轮已结束", "Turn ended")).FontSize(10.5).TextColor(p.TextDim).
							Tooltip(a.tr("当前对话没有正在跟踪的任务。", "No tasks are being tracked in this conversation."))
					}
					if msg.RecoveryReason != "" && !isStreaming {
						ui.Text(c, a.tr("已尝试恢复 1 次", "Recovery attempted once")).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Tooltip(msg.RecoveryReason)
					}
				})
			}
		}
	})
}

// aiStickyApprovalCard pins high-impact tool confirmations directly above the
// Review Tray & Composer (NEVER scrolls out of view; supports ⌘↵ / Esc).
func (a *App) aiStickyApprovalCard(c *ui.Context, p theme.Palette, req *ai.PendingApproval) {
	if req.Command != nil {
		a.aiCommandRequest(c, p, req)
		return
	}
	verb, reason := req.Verb, req.Reason
	if UILocale() == "en" && req.ReasonEN != "" {
		verb, reason = req.ToolName, req.ReasonEN
	}
	ui.Column(c.Key("ai-sticky-approval-"+req.ID)).FillWidth().Padding(9, 10).Gap(6).
		Background(p.Warning.Alpha(0.11)).BorderWidth(1.5, 0, 0, 0).BorderColor(p.Warning).Children(func() {
		ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconAlert, 13, p.Warning)
			ui.Textf(c, a.tr("等待确认 · %s", "Approval Required · %s"), verb).
				FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
		})
		if reason != "" {
			ui.Text(c, reason).FillWidth().Wrap().FontSize(10.5).TextColor(p.Warning)
		}
		if req.Target != "" {
			ui.Box(c).FillWidth().Padding(4, 7).Radius(4).Background(p.CardBg.Alpha(0.85)).
				BorderWidth(1).BorderColor(p.Border).Children(func() {
				preview := req.Preview
				if preview == "" {
					preview = req.Target
				}
				if r := []rune(preview); len(r) > 260 {
					preview = string(r[:260]) + "…"
				}
				ui.Text(c, preview).FontSize(10.5).TextColor(p.Text).Wrap()
			})
		}
		ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			denyBtn := ui.Row(c.Key("ai-appr-deny")).Height(24).Padding(0, 9).Center().
				Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
			if denyBtn.Hovered() {
				denyBtn.Background(p.Error.Alpha(0.14)).BorderColor(p.Error.Alpha(0.4))
			}
			denyBtn.Children(func() {
				ui.Text(c, a.tr("拒绝 (Esc)", "Deny (Esc)")).FontSize(11).TextColor(p.TextMuted).SingleLine()
			})
			if denyBtn.Clicked() {
				a.ai.mgr.ResolveApprovalRequest(req, ai.DecisionDeny)
				a.publishWindowAttentionToHub()
			}

			snoozeBtn := ui.Row(c.Key("ai-appr-snooze-"+req.ID)).Height(24).Padding(0, 7).Center().
				Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Role(ui.RoleButton).Label(a.tr("稍后处理", "Snooze")).
				Tooltip(a.tr("15 分钟内不再主动弹窗打扰（仍计入待审批）", "Snooze alerts for 15m (still counts as blocking)"))
			if snoozeBtn.Hovered() {
				snoozeBtn.Background(p.Hover)
			}
			snoozeBtn.Children(func() {
				lbl := a.tr("稍后", "Snooze")
				col := p.TextMuted
				if req.Snoozed {
					lbl = a.tr("已稍后", "Snoozed")
					col = p.Warning
				}
				ui.Text(c, lbl).FontSize(10.5).TextColor(col).SingleLine()
			})
			if snoozeBtn.Clicked() {
				a.ai.mgr.SnoozeApproval(req.SessionID, req.ID, time.Now().Add(15*time.Minute))
				a.publishWindowAttentionToHub()
				a.statusMsg = a.tr("已暂停该审批提醒 15 分钟（任务仍处于等待状态）", "Snoozed approval alerts for 15m (task remains blocked)")
			}

			ui.Box(c).Grow(1)

			if req.AllowsCategoryGrant() {
				sessBtn := ui.Row(c.Key("ai-appr-sess")).Height(24).Padding(0, 8).Center().
					Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
				if sessBtn.Hovered() {
					sessBtn.Background(p.Hover)
				}
				sessBtn.Children(func() {
					ui.Text(c, a.tr("本会话允许", "Allow Session")).FontSize(10.5).TextColor(p.Text).SingleLine()
				})
				if sessBtn.Clicked() {
					a.ai.mgr.ResolveApprovalRequest(req, ai.DecisionAllowSession)
					a.publishWindowAttentionToHub()
				}
			}

			allowBtn := ui.Row(c.Key("ai-appr-allow")).Height(24).Padding(0, 10).Center().
				Radius(theme.RadiusRow).Background(p.AIViolet).Cursor(ui.CursorPointer)
			if allowBtn.Hovered() {
				allowBtn.Background(p.AIViolet.Alpha(0.85))
			}
			allowBtn.Children(func() {
				ui.Textf(c, a.tr("允许 (%s)", "Allow (%s)"), keymap.DisplayStroke("⌘↵")).
					FontSize(11).Bold().TextColor(p.OnAccent).SingleLine()
			})
			if allowBtn.Clicked() {
				a.ai.mgr.ResolveApprovalRequest(req, ai.DecisionAllowOnce)
				a.publishWindowAttentionToHub()
			}
		})
	})
}

func (a *App) aiPendingQuestionCard(c *ui.Context, p theme.Palette, q *ai.PendingQuestion) {
	isScheduleTranscript := a.ai.popover == "schedules" && a.ai.schedules.page == "transcript"
	draft := a.questionDraft(q.ID)
	if isScheduleTranscript && draft == "" && a.ai.schedules.answer != "" {
		draft = a.ai.schedules.answer
	}

	clearDraft := func() {
		draft = ""
		a.clearQuestionDraft(q.ID)
		if isScheduleTranscript {
			a.ai.schedules.answer = ""
		}
	}

	ui.Column(c.Key("ai-question-card-"+q.ID)).FillWidth().Padding(9, 10).Gap(6).
		Background(p.Accent.Alpha(0.10)).BorderWidth(1.5, 0, 0, 0).BorderColor(p.Accent).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconAI, 13, p.Accent)
			hdr := strings.TrimSpace(q.Header)
			if hdr == "" {
				hdr = a.tr("AI 追问确认", "Agent Question")
			}
			ui.Text(c, hdr).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).SingleLine()
			snoozeBtn := ui.Row(c.Key("ai-q-snooze-"+q.ID)).Height(20).Padding(0, 6).Center().Radius(4).Cursor(ui.CursorPointer).
				Role(ui.RoleButton).Label(a.tr("稍后处理", "Snooze")).
				Tooltip(a.tr("15 分钟内不再主动弹窗打扰（仍计入待回答）", "Snooze alerts for 15m (still counts as blocking)"))
			if snoozeBtn.Hovered() {
				snoozeBtn.Background(p.Hover)
			}
			snoozeBtn.Children(func() {
				lbl := a.tr("稍后", "Snooze")
				col := p.TextDim
				if q.Snoozed {
					lbl = a.tr("已稍后", "Snoozed")
					col = p.Warning
				}
				ui.Text(c, lbl).FontSize(10).TextColor(col).SingleLine()
			})
			if snoozeBtn.Clicked() {
				a.ai.mgr.SnoozeQuestion(q.SessionID, q.ID, time.Now().Add(15*time.Minute))
				a.publishWindowAttentionToHub()
				a.statusMsg = a.tr("已暂停该追问提醒 15 分钟（任务仍处于等待状态）", "Snoozed question alerts for 15m (task remains blocked)")
			}
			skipBtn := ui.Row(c.Key("ai-q-skip-"+q.ID)).Height(20).Padding(0, 6).Center().Radius(4).Cursor(ui.CursorPointer)
			if skipBtn.Hovered() {
				skipBtn.Background(p.Hover)
			}
			skipBtn.Children(func() {
				ui.Text(c, a.tr("跳过 (Esc)", "Skip")).FontSize(10).TextColor(p.TextDim).SingleLine()
			})
			if skipBtn.Clicked() {
				clearDraft()
				a.ai.mgr.ResolveQuestionRequest(q.SessionID, q.ID, "")
				a.publishWindowAttentionToHub()
			}
		})
		ui.Text(c, q.Question).FontSize(11.5).TextColor(p.Text).Wrap()

		if len(q.Options) > 0 {
			ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
				for idx, opt := range q.Options {
					o := opt
					btn := ui.Row(c.Key(fmt.Sprintf("ai-q-opt-%s-%d", q.ID, idx))).Height(24).Padding(0, 9).Center().
						Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Accent.Alpha(0.40)).
						Cursor(ui.CursorPointer)
					if o.Description != "" {
						btn.Tooltip(o.Description)
					}
					if btn.Hovered() {
						btn.Background(p.Accent.Alpha(0.18))
					}
					btn.Children(func() {
						ui.Text(c, o.Label).FontSize(11).Bold().TextColor(p.Accent).SingleLine()
					})
					if btn.Clicked() {
						clearDraft()
						a.ai.mgr.ResolveQuestionRequest(q.SessionID, q.ID, o.Label)
						a.publishWindowAttentionToHub()
					}
				}
			})
		}

		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			inp := ui.TextInput(c.Key("ai-q-custom-"+q.ID), &draft).Grow(1).
				Placeholder(a.tr("或输入自定义回答…", "Or type a custom answer…"))
			a.setQuestionDraft(q.ID, draft)
			if isScheduleTranscript {
				a.ai.schedules.answer = draft
			}
			sendAnswer := func() {
				ans := strings.TrimSpace(draft)
				if ans == "" {
					return
				}
				clearDraft()
				a.ai.mgr.ResolveQuestionRequest(q.SessionID, q.ID, ans)
				a.publishWindowAttentionToHub()
			}
			if inp.Focused() && c.Shortcut(0, ui.KeyEnter) {
				sendAnswer()
			}
			subBtn := ui.Row(c.Key("ai-q-submit-"+q.ID)).Height(24).Padding(0, 10).Center().
				Radius(theme.RadiusRow).Background(p.Accent).Cursor(ui.CursorPointer)
			if subBtn.Hovered() {
				subBtn.Background(p.Accent.Alpha(0.86))
			}
			subBtn.Children(func() {
				ui.Text(c, a.tr("回答", "Reply")).FontSize(11).Bold().TextColor(p.OnAccent).SingleLine()
			})
			if subBtn.Clicked() {
				sendAnswer()
			}
		})
	})
}

type unsentPromptOrigin struct {
	HasOrigin            bool
	FromQueuedOrigin     bool // true when derived from frozen ai.QueuedItemOrigin
	MissingAtQueue       bool
	SessionEpoch         uint64
	HasSessionEpoch      bool
	DelEpoch             uint64
	HasDeleteEpoch       bool
	BackendID            string
	BackendKind          ai.BackendKind
	HasBackendInst       bool
	BackendInst          ai.Backend
	BackendGen           uint64
	Model                string
	ContextEpoch         uint64
	ContextEpochCaptured bool
	HasPolicySnapshot    bool // true when Mode/Approval/ForceReadOnly/Writable/Worktree metadata were captured
	Mode                 ai.AgentMode
	Approval             ai.ApprovalPolicy
	ForceReadOnly        bool
	ScopeRoot            string
	FollowActiveFile     bool
	HasScopeEpoch        bool
	ScopeEpoch           uint64
	Scope                ai.ScopeBinding
	Writable             bool
	IsWorktree           bool
	Workdir              string
	RepoRoot             string
	WorktreeGitDir       string
	WorktreeInstanceID   string
	WorktreeBranch       string
	WorktreeDetached     bool
}

func sameEffectiveModelUI(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if strings.EqualFold(ta, "default") {
		ta = ""
	}
	if strings.EqualFold(tb, "default") {
		tb = ""
	}
	return ta == tb
}

func captureUnsentPromptOrigin(snap ai.Session, spec *ai.TargetSpec) unsentPromptOrigin {
	return captureUnsentPromptOriginWithMgr(nil, snap, spec)
}

func captureUnsentPromptOriginWithMgr(mgr *ai.Manager, snap ai.Session, spec *ai.TargetSpec) unsentPromptOrigin {
	isWT := snap.BoundIsWorktree ||
		snap.BoundWorktreeDetached ||
		!isEmptyWorkspacePath(snap.BoundWorktreeGitDir) ||
		strings.TrimSpace(snap.BoundWorktreeInstanceID) != "" ||
		strings.TrimSpace(snap.BoundWorktreeBranch) != "" ||
		(spec != nil && spec.Location == ai.LocationWorktree)

	workdir := rawWorkspacePath(snap.BoundWorkdir)
	if workdir == "" && spec != nil {
		workdir = rawWorkspacePath(spec.Workdir)
	}
	if workdir == "" {
		workdir = rawWorkspacePath(snap.WorkspaceRoot)
	}
	repoRoot := rawWorkspacePath(snap.BoundRepoRoot)
	if repoRoot == "" && spec != nil {
		repoRoot = rawWorkspacePath(spec.RepoCanonicalID)
	}
	gitDir := rawWorkspacePath(snap.BoundWorktreeGitDir)
	if gitDir == "" && spec != nil {
		gitDir = rawWorkspacePath(spec.WorktreeGitDir)
	}
	instID := strings.TrimSpace(snap.BoundWorktreeInstanceID)
	if instID == "" && spec != nil {
		instID = strings.TrimSpace(spec.WorktreeInstanceID)
	}
	detached := snap.BoundWorktreeDetached || (spec != nil && spec.WorktreeDetached)
	branch := strings.TrimSpace(snap.BoundWorktreeBranch)
	if branch == "" && !detached && spec != nil {
		branch = strings.TrimSpace(spec.Branch)
	}
	wantWritable := !snap.ForceReadOnly && snap.Mode != ai.ModeAsk && snap.Mode != ai.ModePlan && snap.Approval != ai.ApprovalReadOnly &&
		(spec == nil || spec.Permission != ai.PermReadOnly)
	bid := strings.TrimSpace(snap.BackendID)
	bkind := snap.BackendKind
	var epoch uint64
	var delEpoch uint64
	var hasSessionEpoch bool
	var hasDeleteEpoch bool
	var inst ai.Backend
	hasInst := false
	var scopeBinding ai.ScopeBinding
	scopeEpoch := snap.ScopeEpoch
	if mgr != nil {
		epoch = mgr.SessionEpoch(snap.ID)
		hasSessionEpoch = epoch != 0
		delEpoch = mgr.SessionDeleteEpoch(snap.ID)
		hasDeleteEpoch = true
		if bid != "" {
			inst = mgr.Backend(bid)
			hasInst = true
			if inst != nil {
				bkind = inst.Kind()
			}
		}
		if strings.TrimSpace(snap.ID) != "" {
			if sb, err := mgr.CaptureSessionScopeBinding(snap.ID); err == nil && sb.Captured &&
				sb.ScopeRoot == snap.ScopeRoot && sb.FollowActiveFile == snap.FollowActiveFile {
				scopeBinding = sb
				if sb.ScopeEpoch > scopeEpoch {
					scopeEpoch = sb.ScopeEpoch
				}
			}
		}
	}
	return unsentPromptOrigin{
		HasOrigin:            true,
		SessionEpoch:         epoch,
		HasSessionEpoch:      hasSessionEpoch,
		DelEpoch:             delEpoch,
		HasDeleteEpoch:       hasDeleteEpoch,
		BackendID:            bid,
		BackendKind:          bkind,
		HasBackendInst:       hasInst,
		BackendInst:          inst,
		Model:                strings.TrimSpace(snap.Model),
		ContextEpoch:         snap.ContextEpoch,
		ContextEpochCaptured: true,
		HasPolicySnapshot:    true,
		Mode:                 snap.Mode,
		Approval:             snap.Approval,
		ForceReadOnly:        snap.ForceReadOnly,
		ScopeRoot:            snap.ScopeRoot,
		FollowActiveFile:     snap.FollowActiveFile,
		HasScopeEpoch:        true,
		ScopeEpoch:           scopeEpoch,
		Scope:                scopeBinding,
		Writable:             wantWritable,
		IsWorktree:           isWT,
		Workdir:              workdir,
		RepoRoot:             repoRoot,
		WorktreeGitDir:       gitDir,
		WorktreeInstanceID:   instID,
		WorktreeBranch:       branch,
		WorktreeDetached:     detached,
	}
}

// unsentPromptOriginFromQueuedItem converts an ai.QueuedItem's frozen Origin
// into an unsentPromptOrigin + (targetID, runID) WITHOUT ever reconstructing
// route, backend, instance, model, ContextEpoch, scope, target, or workdir
// provenance from the current session. Fails closed (ok=false) when Origin is
// uncaptured, ContextEpochCaptured is false, or backend was missing at queue.
func unsentPromptOriginFromQueuedItem(item ai.QueuedItem, snap *ai.Session, spec *ai.TargetSpec) (origin unsentPromptOrigin, targetID, runID string, ok bool) {
	qo := item.Origin
	if !qo.Captured || !qo.ContextEpochCaptured || qo.MissingAtQueue {
		return unsentPromptOrigin{
			HasOrigin:            false,
			FromQueuedOrigin:     true,
			MissingAtQueue:       qo.MissingAtQueue,
			ContextEpochCaptured: qo.ContextEpochCaptured,
		}, strings.TrimSpace(qo.TargetID), "", false
	}
	targetID = strings.TrimSpace(qo.TargetID)
	origin = unsentPromptOrigin{
		HasOrigin:            true,
		FromQueuedOrigin:     true,
		MissingAtQueue:       qo.MissingAtQueue,
		SessionEpoch:         qo.SessionEpoch,
		HasSessionEpoch:      qo.SessionEpoch != 0,
		DelEpoch:             qo.DelEpoch,
		HasDeleteEpoch:       true,
		BackendID:            strings.TrimSpace(qo.BackendID),
		BackendKind:          qo.BackendKind,
		HasBackendInst:       true,
		BackendInst:          qo.BackendInst,
		BackendGen:           qo.BackendGen,
		Model:                strings.TrimSpace(qo.Model),
		ContextEpoch:         qo.ContextEpoch,
		ContextEpochCaptured: true,
		ScopeRoot:            qo.ScopeRoot,
		FollowActiveFile:     qo.FollowActiveFile,
		HasScopeEpoch:        true,
		ScopeEpoch:           qo.ScopeEpoch,
		Scope:                qo.Scope.Clone(),
		Workdir:              rawWorkspacePath(qo.Workdir),
	}
	// Enrich policy/worktree snapshot ONLY when the current session still has
	// the same target and workdir; NEVER overwrite any frozen route field.
	if snap != nil && strings.TrimSpace(snap.TargetID) == targetID {
		var matchedSpec *ai.TargetSpec
		if targetID != "" && spec != nil && strings.TrimSpace(spec.TargetID) == targetID {
			matchedSpec = spec
			runID = strings.TrimSpace(spec.RunID)
		}
		curWD := rawWorkspacePath(snap.BoundWorkdir)
		if curWD == "" && matchedSpec != nil {
			curWD = rawWorkspacePath(matchedSpec.Workdir)
		}
		if curWD == "" {
			curWD = rawWorkspacePath(snap.WorkspaceRoot)
		}
		if origin.Workdir == "" || curWD == "" || sameRawWorkspaceDir(origin.Workdir, curWD) {
			isWT := snap.BoundIsWorktree ||
				snap.BoundWorktreeDetached ||
				!isEmptyWorkspacePath(snap.BoundWorktreeGitDir) ||
				strings.TrimSpace(snap.BoundWorktreeInstanceID) != "" ||
				strings.TrimSpace(snap.BoundWorktreeBranch) != "" ||
				(matchedSpec != nil && matchedSpec.Location == ai.LocationWorktree)
			repoRoot := rawWorkspacePath(snap.BoundRepoRoot)
			if repoRoot == "" && matchedSpec != nil {
				repoRoot = rawWorkspacePath(matchedSpec.RepoCanonicalID)
			}
			gitDir := rawWorkspacePath(snap.BoundWorktreeGitDir)
			if gitDir == "" && matchedSpec != nil {
				gitDir = rawWorkspacePath(matchedSpec.WorktreeGitDir)
			}
			instID := strings.TrimSpace(snap.BoundWorktreeInstanceID)
			if instID == "" && matchedSpec != nil {
				instID = strings.TrimSpace(matchedSpec.WorktreeInstanceID)
			}
			detached := snap.BoundWorktreeDetached || (matchedSpec != nil && matchedSpec.WorktreeDetached)
			branch := strings.TrimSpace(snap.BoundWorktreeBranch)
			if branch == "" && !detached && matchedSpec != nil {
				branch = strings.TrimSpace(matchedSpec.Branch)
			}
			wantWritable := !snap.ForceReadOnly && snap.Mode != ai.ModeAsk && snap.Mode != ai.ModePlan && snap.Approval != ai.ApprovalReadOnly &&
				(matchedSpec == nil || matchedSpec.Permission != ai.PermReadOnly)
			origin.HasPolicySnapshot = true
			origin.Mode = snap.Mode
			origin.Approval = snap.Approval
			origin.ForceReadOnly = snap.ForceReadOnly
			origin.Writable = wantWritable
			origin.IsWorktree = isWT
			origin.RepoRoot = repoRoot
			origin.WorktreeGitDir = gitDir
			origin.WorktreeInstanceID = instID
			origin.WorktreeBranch = branch
			origin.WorktreeDetached = detached
		}
	}
	return origin, targetID, runID, true
}

func (a *App) validateRecoveredOriginAgainstSession(
	activeMgr *ai.Manager,
	sid string,
	snap ai.Session,
	policy ai.SessionPolicyState,
	hasPolicy bool,
	targetID, runID string,
	origin unsentPromptOrigin,
) (contextInvalid, identityInvalid bool) {
	tid := strings.TrimSpace(targetID)
	rid := strings.TrimSpace(runID)

	if origin.FromQueuedOrigin && (!origin.HasOrigin || !origin.ContextEpochCaptured || origin.MissingAtQueue) {
		return true, false
	}

	// Execution-time origin context verification against local snapshot.
	if origin.HasOrigin {
		if origin.SessionEpoch != 0 && activeMgr.SessionEpoch(sid) != origin.SessionEpoch {
			contextInvalid = true
		}
		curBID := strings.TrimSpace(snap.BackendID)
		if !contextInvalid && curBID != origin.BackendID {
			contextInvalid = true
		}
		if !contextInvalid && origin.BackendKind != "" && snap.BackendKind != "" && snap.BackendKind != origin.BackendKind {
			contextInvalid = true
		}
		if !contextInvalid && origin.HasBackendInst {
			curInst := activeMgr.Backend(curBID)
			if origin.BackendInst == nil || curInst == nil || curInst != origin.BackendInst {
				contextInvalid = true
			}
		}
		if !contextInvalid && !sameEffectiveModelUI(snap.Model, origin.Model) {
			contextInvalid = true
		}
		if !contextInvalid && snap.ContextEpoch != origin.ContextEpoch {
			contextInvalid = true
		}
		if !contextInvalid && origin.HasPolicySnapshot &&
			(snap.Mode != origin.Mode || snap.Approval != origin.Approval || snap.ForceReadOnly != origin.ForceReadOnly) {
			contextInvalid = true
		}
		if !contextInvalid && (snap.ScopeRoot != origin.ScopeRoot || snap.FollowActiveFile != origin.FollowActiveFile) {
			contextInvalid = true
		}
		if !contextInvalid && origin.HasScopeEpoch && snap.ScopeEpoch != origin.ScopeEpoch {
			contextInvalid = true
		}
		if !contextInvalid && origin.Scope.Captured {
			if err := origin.Scope.Verify(a.activeEngine()); err != nil {
				contextInvalid = true
			} else if curScope, err := activeMgr.CaptureSessionScopeBinding(sid); err != nil || !curScope.Captured || !origin.Scope.Equal(curScope) {
				contextInvalid = true
			}
		}
	}

	// Cross-window live execution policy validation.
	if !contextInvalid && hasPolicy && policy.Initialized {
		if policy.Deleted || policy.PendingRebind {
			contextInvalid = true
		} else if origin.HasOrigin {
			polBID := strings.TrimSpace(policy.BackendID)
			if polBID != "" && origin.BackendID != "" && polBID != origin.BackendID {
				contextInvalid = true
			} else if origin.BackendKind != "" && policy.BackendKind != "" && policy.BackendKind != origin.BackendKind {
				contextInvalid = true
			} else if !sameEffectiveModelUI(policy.Model, origin.Model) {
				contextInvalid = true
			} else if policy.ContextEpoch != origin.ContextEpoch {
				contextInvalid = true
			} else if origin.HasPolicySnapshot &&
				(policy.Mode != origin.Mode || policy.Approval != origin.Approval || policy.ForceReadOnly != origin.ForceReadOnly) {
				contextInvalid = true
			} else if policy.ScopeRoot != origin.ScopeRoot || policy.FollowActiveFile != origin.FollowActiveFile {
				contextInvalid = true
			} else if origin.HasScopeEpoch && policy.ScopeEpoch != origin.ScopeEpoch {
				contextInvalid = true
			} else if origin.HasPolicySnapshot && origin.Writable &&
				(policy.ForceReadOnly || policy.Mode == ai.ModeAsk || policy.Mode == ai.ModePlan || policy.Approval == ai.ApprovalReadOnly) {
				contextInvalid = true
			} else if sessionPolicyBindingDriftReason(snap, policy, !origin.HasPolicySnapshot || origin.Writable) != "" {
				contextInvalid = true
			}
		} else if sessionPolicyRouteDrift(snap, policy) {
			contextInvalid = true
		}
	}

	if contextInvalid {
		return true, false
	}

	// Target binding, RunID generation, originating worktree identity, and live worktree validation.
	hub := a.appHub()
	snapTID := strings.TrimSpace(snap.TargetID)
	var spec *ai.TargetSpec
	if tid != "" {
		if hub == nil {
			contextInvalid = true
		} else {
			spec = hub.Target(tid)
			if spec == nil {
				contextInvalid = true
			} else if snapTID != tid {
				contextInvalid = true
			} else if strings.TrimSpace(spec.SessionID) != "" && strings.TrimSpace(spec.SessionID) != sid {
				contextInvalid = true
			} else if (spec.CleanupState != "" && spec.CleanupState != ai.CleanupNone) ||
				(spec.LandState != "" && spec.LandState != ai.LandNone) ||
				(spec.Availability != "" && spec.Availability != ai.AvailAvailable) ||
				(origin.HasOrigin && origin.HasPolicySnapshot && origin.Writable && spec.Permission == ai.PermReadOnly) ||
				ai.HasPendingRebindTx(spec) {
				contextInvalid = true
			}
		}
	} else {
		if snapTID != "" || rid != "" {
			contextInvalid = true
		} else if hub != nil && a.linkedTargetForSessionInHub(hub, snap) != nil {
			contextInvalid = true
		}
	}
	if !contextInvalid && rid != "" {
		if spec == nil || strings.TrimSpace(spec.RunID) != rid {
			contextInvalid = true
		}
	}
	if contextInvalid {
		return true, false
	}

	isWT := snap.BoundIsWorktree ||
		snap.BoundWorktreeDetached ||
		!isEmptyWorkspacePath(snap.BoundWorktreeGitDir) ||
		strings.TrimSpace(snap.BoundWorktreeInstanceID) != "" ||
		strings.TrimSpace(snap.BoundWorktreeBranch) != "" ||
		(spec != nil && spec.Location == ai.LocationWorktree)
	if origin.HasOrigin {
		curWorkdir := rawWorkspacePath(snap.BoundWorkdir)
		if curWorkdir == "" && spec != nil {
			curWorkdir = rawWorkspacePath(spec.Workdir)
		}
		if curWorkdir == "" {
			curWorkdir = rawWorkspacePath(snap.WorkspaceRoot)
		}
		curRepoRoot := rawWorkspacePath(snap.BoundRepoRoot)
		if curRepoRoot == "" && spec != nil {
			curRepoRoot = rawWorkspacePath(spec.RepoCanonicalID)
		}
		if origin.HasPolicySnapshot {
			if isWT != origin.IsWorktree {
				identityInvalid = true
			} else if origin.IsWorktree {
				curSnapInst := strings.TrimSpace(snap.BoundWorktreeInstanceID)
				curSpecInst := ""
				if spec != nil {
					curSpecInst = strings.TrimSpace(spec.WorktreeInstanceID)
				}
				curGitDir := rawWorkspacePath(snap.BoundWorktreeGitDir)
				if curGitDir == "" && spec != nil {
					curGitDir = rawWorkspacePath(spec.WorktreeGitDir)
				}
				curDetached := snap.BoundWorktreeDetached || (spec != nil && spec.WorktreeDetached)
				curBranch := strings.TrimSpace(snap.BoundWorktreeBranch)
				if curBranch == "" && !curDetached && spec != nil {
					curBranch = strings.TrimSpace(spec.Branch)
				}
				switch {
				case curSnapInst != origin.WorktreeInstanceID:
					identityInvalid = true
				case spec != nil && curSpecInst != origin.WorktreeInstanceID:
					identityInvalid = true
				case origin.WorktreeGitDir != "" && (curGitDir == "" || !sameRawWorkspaceDir(curGitDir, origin.WorktreeGitDir)):
					identityInvalid = true
				case origin.Workdir != "" && (curWorkdir == "" || !sameRawWorkspaceDir(curWorkdir, origin.Workdir)):
					identityInvalid = true
				case origin.RepoRoot != "" && curRepoRoot != "" && !sameRawWorkspaceDir(curRepoRoot, origin.RepoRoot):
					identityInvalid = true
				case origin.WorktreeDetached != curDetached:
					identityInvalid = true
				case strings.TrimSpace(origin.WorktreeBranch) != curBranch:
					identityInvalid = true
				}
			} else {
				if origin.Workdir != "" && curWorkdir != "" && !sameRawWorkspaceDir(curWorkdir, origin.Workdir) {
					identityInvalid = true
				}
				if origin.RepoRoot != "" && curRepoRoot != "" && !sameRawWorkspaceDir(curRepoRoot, origin.RepoRoot) {
					identityInvalid = true
				}
			}
		} else if origin.Workdir != "" && curWorkdir != "" && !sameRawWorkspaceDir(curWorkdir, origin.Workdir) {
			identityInvalid = true
		}
	}
	if !identityInvalid && isWT {
		if ai.IsLegacyUnstampedWorktreeSession(&snap) {
			identityInvalid = true
		} else if spec != nil && (ai.IsLegacyUnstampedWorktreeTarget(spec) ||
			spec.WorktreeDetached != snap.BoundWorktreeDetached ||
			(strings.TrimSpace(snap.BoundWorktreeInstanceID) != "" && strings.TrimSpace(spec.WorktreeInstanceID) != strings.TrimSpace(snap.BoundWorktreeInstanceID)) ||
			(strings.TrimSpace(snap.BoundWorktreeBranch) != "" && strings.TrimSpace(spec.Branch) != "" && strings.TrimSpace(snap.BoundWorktreeBranch) != strings.TrimSpace(spec.Branch)) ||
			(!isEmptyWorkspacePath(snap.BoundWorkdir) && !isEmptyWorkspacePath(spec.Workdir) && !sameRawWorkspaceDir(snap.BoundWorkdir, spec.Workdir))) {
			identityInvalid = true
		} else {
			checkDir := rawWorkspacePath(snap.BoundWorkdir)
			if checkDir == "" && spec != nil {
				checkDir = rawWorkspacePath(spec.Workdir)
			}
			if checkDir == "" {
				checkDir = rawWorkspacePath(snap.WorkspaceRoot)
			}
			repoRoot := rawWorkspacePath(snap.BoundRepoRoot)
			if repoRoot == "" && spec != nil {
				repoRoot = rawWorkspacePath(spec.RepoCanonicalID)
			}
			expGitDir := rawWorkspacePath(snap.BoundWorktreeGitDir)
			if expGitDir == "" && spec != nil {
				expGitDir = rawWorkspacePath(spec.WorktreeGitDir)
			}
			expInst := strings.TrimSpace(snap.BoundWorktreeInstanceID)
			if expInst == "" && spec != nil {
				expInst = strings.TrimSpace(spec.WorktreeInstanceID)
			}
			expectDetached := snap.BoundWorktreeDetached || (spec != nil && spec.WorktreeDetached)
			expBranch := strings.TrimSpace(snap.BoundWorktreeBranch)
			if expBranch == "" && !expectDetached && spec != nil {
				expBranch = strings.TrimSpace(spec.Branch)
			}
			if checkDir == "" {
				identityInvalid = true
			} else if _, _, _, err := ai.VerifyWorktreeInstanceFull(checkDir, repoRoot, expGitDir, expInst, expBranch, expectDetached); err != nil {
				identityInvalid = true
			}
		}
	}
	return contextInvalid, identityInvalid
}

// recoverUnsentRecoveredItemsForSession validates each RecoveredComposerItem
// independently using its own frozen Origin (never reconstructing from current
// session after drift), quarantining invalid items into PendingReconfirmEntries
// and restoring compatible items into the active ComposerDocument in exact order.
func (a *App) recoverUnsentRecoveredItemsForSession(originMgr *ai.Manager, sessionID string, items []RecoveredComposerItem, identityInvalid bool) {
	_ = a.recoverUnsentRecoveredItemsForSessionOpts(originMgr, sessionID, items, identityInvalid, false)
}

func (a *App) recoverUnsentRecoveredItemsForSessionCount(originMgr *ai.Manager, sessionID string, items []RecoveredComposerItem, identityInvalid bool) int {
	return a.recoverUnsentRecoveredItemsForSessionOpts(originMgr, sessionID, items, identityInvalid, true)
}

func (a *App) recoverUnsentRecoveredItemsForSessionOpts(originMgr *ai.Manager, sessionID string, items []RecoveredComposerItem, identityInvalid bool, allowEmptyActiveID bool) int {
	if a == nil || len(items) == 0 {
		return 0
	}
	sid := strings.TrimSpace(sessionID)

	activeMgr := a.ai.mgr
	if activeMgr == nil {
		activeMgr = a.ai.mgrAtomic.Load()
	}
	targetMgr := originMgr
	if targetMgr == nil {
		targetMgr = activeMgr
	}

	allPrompts := func(list []RecoveredComposerItem) []ai.QueuedPrompt {
		out := make([]ai.QueuedPrompt, len(list))
		for i, r := range list {
			out[i] = r.Item
		}
		return out
	}

	contextInvalid := false
	if a.winClosed.Load() || activeMgr == nil || activeMgr.IsClosed() || (originMgr != nil && activeMgr != originMgr) {
		contextInvalid = true
	}
	activeID := strings.TrimSpace(a.ai.activeID)
	sameSession := sid != "" && (activeID == sid || (allowEmptyActiveID && activeID == ""))
	var snap ai.Session
	if !contextInvalid && sameSession {
		var ok bool
		snap, ok = activeMgr.SessionSnapshot(sid)
		if !ok {
			contextInvalid = true
		}
	}
	if !identityInvalid && !contextInvalid && sameSession {
		if a.verifyLiveTargetPhysicalIdentity(sid) != nil {
			identityInvalid = true
		}
	}
	if !sameSession || identityInvalid || contextInvalid {
		if targetMgr != nil && sid != "" {
			addPendingReconfirmEntriesIdempotent(targetMgr, sid, allPrompts(items)...)
			a.ai.sessionsDirty.Store(true)
		}
		return 0
	}

	policy, hasPolicy := activeMgr.LatestEffectivePolicy(sid)
	var validRecs []RecoveredComposerItem
	var stalePrompts []ai.QueuedPrompt
	for _, rec := range items {
		ctxBad, idBad := a.validateRecoveredOriginAgainstSession(activeMgr, sid, snap, policy, hasPolicy, rec.TargetID, rec.RunID, rec.Origin)
		if ctxBad || idBad {
			stalePrompts = append(stalePrompts, rec.Item)
			continue
		}
		if !rec.Origin.HasOrigin {
			rec.Origin = captureUnsentPromptOriginWithMgr(activeMgr, snap, a.linkedTargetForSession(snap))
		}
		validRecs = append(validRecs, rec)
	}
	if len(stalePrompts) > 0 && targetMgr != nil && sid != "" {
		addPendingReconfirmEntriesIdempotent(targetMgr, sid, stalePrompts...)
		a.ai.sessionsDirty.Store(true)
	}
	if len(validRecs) == 0 {
		return 0
	}
	if !a.restoreRecoveredComposerItems(sid, validRecs) {
		if targetMgr != nil && sid != "" {
			addPendingReconfirmEntriesIdempotent(targetMgr, sid, allPrompts(validRecs)...)
			a.ai.sessionsDirty.Store(true)
		}
		return 0
	}
	return len(validRecs)
}

// recoverUnsentPromptForSession safely recovers unsent follow-up prompts for a
// specific session from asynchronous turn completions/aborts. It restores into
// the live composer ONLY when the active manager, active session, target
// binding, run generation, and worktree identity ALL still match; otherwise it
// preserves the active session's draft/attachments/cursor/focus untouched and
// routes items into sessionID's isolated PendingReconfirmEntries list.
func (a *App) recoverUnsentPromptForSession(sessionID, targetID, runID string, items []ai.QueuedPrompt, identityInvalid bool) {
	a.recoverUnsentPromptForSessionWithOrigin(nil, sessionID, targetID, runID, unsentPromptOrigin{}, items, identityInvalid)
}

func (a *App) recoverUnsentPromptForSessionWithMgr(originMgr *ai.Manager, sessionID, targetID, runID string, items []ai.QueuedPrompt, identityInvalid bool) {
	a.recoverUnsentPromptForSessionWithOrigin(originMgr, sessionID, targetID, runID, unsentPromptOrigin{}, items, identityInvalid)
}

func (a *App) recoverUnsentPromptForSessionWithOrigin(originMgr *ai.Manager, sessionID, targetID, runID string, origin unsentPromptOrigin, items []ai.QueuedPrompt, identityInvalid bool) {
	if a == nil || len(items) == 0 {
		return
	}
	recs := make([]RecoveredComposerItem, 0, len(items))
	for _, it := range items {
		recs = append(recs, RecoveredComposerItem{
			Item:     it,
			Origin:   origin,
			TargetID: targetID,
			RunID:    runID,
		})
	}
	a.recoverUnsentRecoveredItemsForSession(originMgr, sessionID, recs, identityInvalid)
}

// NewComposerDocument creates an initialized ComposerDocument for key.
func NewComposerDocument(key ComposerSessionKey) *ComposerDocument {
	return &ComposerDocument{
		SessionKey:   key,
		LastSelStart: -1,
		LastSelEnd:   -1,
	}
}

func cloneComposerSpans(src []ComposerSpan) []ComposerSpan {
	if len(src) == 0 {
		return nil
	}
	out := make([]ComposerSpan, len(src))
	for i, s := range src {
		s.Item.Attachments = slices.Clone(s.Item.Attachments)
		s.Origin.Scope = s.Origin.Scope.Clone()
		out[i] = s
	}
	return out
}

func cloneComposerSeparators(src []ComposerSeparator) []ComposerSeparator {
	if len(src) == 0 {
		return nil
	}
	out := make([]ComposerSeparator, len(src))
	copy(out, src)
	return out
}

func cloneComposerAttachments(src []ComposerAttachment) []ComposerAttachment {
	if len(src) == 0 {
		return nil
	}
	out := make([]ComposerAttachment, len(src))
	for i, a := range src {
		a.RecoveredOwners = slices.Clone(a.RecoveredOwners)
		out[i] = a
	}
	return out
}

func cloneComposerHistory(src []ComposerHistorySnapshot) []ComposerHistorySnapshot {
	if len(src) == 0 {
		return nil
	}
	out := make([]ComposerHistorySnapshot, len(src))
	for i, h := range src {
		h.Spans = cloneComposerSpans(h.Spans)
		h.Separators = cloneComposerSeparators(h.Separators)
		h.Attachments = cloneComposerAttachments(h.Attachments)
		out[i] = h
	}
	return out
}

// Clone returns an isolated deep copy of the ComposerDocument (including spans,
// separators, attachments, and full undo/redo history).
func (d *ComposerDocument) Clone() *ComposerDocument {
	if d == nil {
		return nil
	}
	cp := *d
	cp.Spans = cloneComposerSpans(d.Spans)
	cp.Separators = cloneComposerSeparators(d.Separators)
	cp.Attachments = cloneComposerAttachments(d.Attachments)
	cp.Undo = cloneComposerHistory(d.Undo)
	cp.Redo = cloneComposerHistory(d.Redo)
	if d.ResolvedReconfirmKeys != nil {
		cp.ResolvedReconfirmKeys = make(map[ReconfirmKey]bool, len(d.ResolvedReconfirmKeys))
		for k, v := range d.ResolvedReconfirmKeys {
			cp.ResolvedReconfirmKeys[k] = v
		}
	}
	return &cp
}

func clampUTF8ByteOffset(s string, off int) int {
	if off <= 0 {
		return 0
	}
	if off >= len(s) {
		return len(s)
	}
	for off > 0 && !utf8.RuneStart(s[off]) {
		off--
	}
	return off
}

func runeRangeToByteRange(s string, rStart, rEnd int) (int, int) {
	if rStart > rEnd {
		rStart, rEnd = rEnd, rStart
	}
	if rStart < 0 {
		rStart = 0
	}
	if rEnd < 0 {
		rEnd = 0
	}
	bStart, bEnd := -1, -1
	rIdx := 0
	for bIdx := range s {
		if rIdx == rStart {
			bStart = bIdx
		}
		if rIdx == rEnd {
			bEnd = bIdx
			break
		}
		rIdx++
	}
	if bStart < 0 {
		bStart = len(s)
	}
	if bEnd < 0 {
		bEnd = len(s)
	}
	return bStart, bEnd
}

func byteOffsetToRuneOffset(s string, bOff int) int {
	bOff = clampUTF8ByteOffset(s, bOff)
	return utf8.RuneCountInString(s[:bOff])
}

func isIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func isInlineBoundaryBefore(text string, start int) bool {
	if start <= 0 || start > len(text) {
		return true
	}
	rPrev, _ := utf8.DecodeLastRuneInString(text[:start])
	rFirst, _ := utf8.DecodeRuneInString(text[start:])
	if unicode.IsSpace(rPrev) || unicode.IsPunct(rPrev) || unicode.IsSymbol(rPrev) {
		return true
	}
	return !(isIdentRune(rPrev) && isIdentRune(rFirst))
}

func isInlineBoundaryAfter(text string, end int) bool {
	if end < 0 || end >= len(text) {
		return true
	}
	rLast, _ := utf8.DecodeLastRuneInString(text[:end])
	rNext, _ := utf8.DecodeRuneInString(text[end:])
	if unicode.IsSpace(rNext) || unicode.IsPunct(rNext) || unicode.IsSymbol(rNext) {
		return true
	}
	return !(isIdentRune(rLast) && isIdentRune(rNext))
}

func findSegmentInRange(text string, from, to int, seg string, occupied [][2]int, inlineAllowed bool) (int, int, bool) {
	if strings.TrimSpace(seg) == "" || from < 0 || to > len(text) || from >= to || to-from < len(seg) {
		return -1, -1, false
	}
	overlaps := func(s, e int) bool {
		for _, r := range occupied {
			if s < r[1] && e > r[0] {
				return true
			}
		}
		return false
	}
	searchFrom := from
	for searchFrom <= to-len(seg) {
		rel := strings.Index(text[searchFrom:to], seg)
		if rel < 0 {
			return -1, -1, false
		}
		s := searchFrom + rel
		e := s + len(seg)
		var leftOK, rightOK bool
		if inlineAllowed {
			leftOK = isInlineBoundaryBefore(text, s)
			rightOK = isInlineBoundaryAfter(text, e)
		} else {
			leftOK = s == 0 || text[s-1] == '\n'
			rightOK = e == len(text) || text[e] == '\n'
		}
		if leftOK && rightOK && !overlaps(s, e) {
			return s, e, true
		}
		searchFrom = s + 1
	}
	return -1, -1, false
}

func findBoundedSegmentInRange(text string, from, to int, seg string, occupied [][2]int) (int, int, bool) {
	if s, e, ok := findSegmentInRange(text, from, to, seg, occupied, false); ok {
		return s, e, true
	}
	return findSegmentInRange(text, from, to, seg, occupied, true)
}

func (d *ComposerDocument) snapshotState(reason ComposerEditReason, editStart, oldEnd, newEnd int, beforeSlice, afterSlice string) ComposerHistorySnapshot {
	return ComposerHistorySnapshot{
		Revision:    d.Revision,
		Reason:      reason,
		EditStart:   editStart,
		OldEnd:      oldEnd,
		NewEnd:      newEnd,
		BeforeSlice: beforeSlice,
		AfterSlice:  afterSlice,
		Text:        d.Text,
		Spans:       cloneComposerSpans(d.Spans),
		Separators:  cloneComposerSeparators(d.Separators),
		Attachments: cloneComposerAttachments(d.Attachments),
	}
}

func (d *ComposerDocument) pushUndo(reason ComposerEditReason, editStart, oldEnd, newEnd int, beforeSlice, afterSlice string) {
	if d == nil {
		return
	}
	d.Undo = append(d.Undo, d.snapshotState(reason, editStart, oldEnd, newEnd, beforeSlice, afterSlice))
	if len(d.Undo) > composerDocMaxHistory {
		// Preserve the first post-restore baseline snapshot (immediately after
		// the latest ComposerEditRestore) so deep undo back to a restored state
		// always finds its exact provenance snapshot.
		dropIdx := 0
		restoreIdx := -1
		for i := len(d.Undo) - 1; i >= 0; i-- {
			if d.Undo[i].Reason == ComposerEditRestore {
				restoreIdx = i
				break
			}
		}
		if restoreIdx >= 0 && restoreIdx+1 < len(d.Undo)-1 {
			if restoreIdx > 0 {
				dropIdx = 0
			} else {
				// Keep entry 0 (restore boundary) and entry 1 (first post-restore baseline).
				dropIdx = 2
			}
		}
		if dropIdx >= len(d.Undo) {
			dropIdx = 0
		}
		d.Undo = slices.Delete(d.Undo, dropIdx, dropIdx+1)
	}
	d.Redo = nil
}

// RecordSelection records the last observed UTF-8 byte selection range in the
// composer editor widget.
func (d *ComposerDocument) RecordSelection(bStart, bEnd int) {
	if d == nil {
		return
	}
	if bStart > bEnd {
		bStart, bEnd = bEnd, bStart
	}
	d.LastSelStart = clampUTF8ByteOffset(d.Text, bStart)
	d.LastSelEnd = clampUTF8ByteOffset(d.Text, bEnd)
	d.HasLastSel = true
}

// LiveAttachments returns a cloned slice of the current composer attachments.
func (d *ComposerDocument) LiveAttachments() []ai.ContextAttachment {
	if d == nil || len(d.Attachments) == 0 {
		return nil
	}
	out := make([]ai.ContextAttachment, len(d.Attachments))
	for i, a := range d.Attachments {
		out[i] = a.Current
	}
	return out
}

// HasQueueID reports whether an active or ambiguous recovered span with queueID
// is currently present in the document.
func (d *ComposerDocument) HasQueueID(queueID string) bool {
	qid := strings.TrimSpace(queueID)
	if d == nil || qid == "" {
		return false
	}
	for _, s := range d.Spans {
		if strings.TrimSpace(s.QueueID) == qid &&
			(s.State == ComposerSpanIntact || s.State == ComposerSpanAmbiguous || d.hasAttachmentsForSpan(s.SegmentID)) {
			return true
		}
	}
	return false
}

// HasDriftedAmbiguity reports whether the document currently contains an
// unresolved drifted ambiguous span that must be confirmed or edited before
// sending.
func (d *ComposerDocument) HasDriftedAmbiguity() bool {
	if d == nil {
		return false
	}
	for _, s := range d.Spans {
		if s.State == ComposerSpanAmbiguous && s.DriftedAmbiguous &&
			s.Start >= 0 && s.End <= len(d.Text) && s.End >= s.Start &&
			d.Text[s.Start:s.End] == s.OriginalText {
			return true
		}
	}
	return false
}

func reconfirmKeyMatchesSpan(key ReconfirmKey, s ComposerSpan) bool {
	if key.NoSpanItem {
		return false
	}
	ksid := strings.TrimSpace(key.SessionID)
	ssid := strings.TrimSpace(s.SessionID)
	if ksid != "" && ssid != "" && ssid != ksid {
		return false
	}
	spanKey := s.reconfirmKey()
	// Zero is a valid epoch when Has* is set; never treat it as a wildcard.
	if key.HasSessionEpoch || key.SessionEpoch != 0 {
		if !(spanKey.HasSessionEpoch || spanKey.SessionEpoch != 0) || spanKey.SessionEpoch != key.SessionEpoch {
			return false
		}
	}
	if key.HasDeleteEpoch || key.DeleteEpoch != 0 {
		if !(spanKey.HasDeleteEpoch || spanKey.DeleteEpoch != 0) || spanKey.DeleteEpoch != key.DeleteEpoch {
			return false
		}
	}
	if key.HasSegmentID || key.SegmentID != 0 {
		if s.SegmentID != key.SegmentID {
			return false
		}
	}
	kqid := strings.TrimSpace(key.QueueID)
	if kqid != "" {
		return strings.TrimSpace(s.QueueID) == kqid
	}
	return (key.HasSegmentID || key.SegmentID != 0) && key.SegmentID != 0
}

func (d *ComposerDocument) markReconfirmKeyResolved(key ReconfirmKey) {
	if d == nil {
		return
	}
	key.SessionID = strings.TrimSpace(key.SessionID)
	key.QueueID = strings.TrimSpace(key.QueueID)
	if key.QueueID == "" && (!key.HasSegmentID || key.SegmentID == 0) {
		return
	}
	if d.ResolvedReconfirmKeys == nil {
		d.ResolvedReconfirmKeys = make(map[ReconfirmKey]bool)
	}
	d.ResolvedReconfirmKeys[key] = true
}

func (d *ComposerDocument) isSpanReconfirmResolved(s ComposerSpan) bool {
	if d == nil || len(d.ResolvedReconfirmKeys) == 0 {
		return false
	}
	if d.ResolvedReconfirmKeys[s.reconfirmKey()] {
		return true
	}
	for rk := range d.ResolvedReconfirmKeys {
		if reconfirmKeyMatchesSpan(rk, s) {
			return true
		}
	}
	return false
}

func (d *ComposerDocument) applyDurableReconfirmResolutions() {
	if d == nil || len(d.ResolvedReconfirmKeys) == 0 {
		return
	}
	for i := range d.Spans {
		s := &d.Spans[i]
		if !d.isSpanReconfirmResolved(*s) {
			continue
		}
		s.DriftedAmbiguous = false
		if s.State == ComposerSpanAmbiguous {
			s.State = ComposerSpanDeleted
			s.Start, s.End = -1, -1
		}
	}
}

// matchingDriftedAmbiguousSpans returns the exact indices of unresolved
// DriftedAmbiguous spans identified by key. Whenever key.QueueID or
// key.SegmentID is non-empty, matching is STRICTLY by exact OriginKey
// (SessionID, SessionEpoch, DeleteEpoch, QueueID, SegmentID) with ZERO text or
// TrimSpace fallback. Legacy ID-less entries match ONLY when there is strictly
// ONE unresolved ID-less ambiguous span in the same session/delete epoch with
// exact OriginalText equality.
func (d *ComposerDocument) matchingDriftedAmbiguousSpans(key ReconfirmKey, legacyText string) []int {
	if d == nil || key.NoSpanItem {
		return nil
	}
	key.SessionID = strings.TrimSpace(key.SessionID)
	key.QueueID = strings.TrimSpace(key.QueueID)

	if key.QueueID != "" || key.HasSegmentID || key.SegmentID != 0 {
		var matched []int
		for i, s := range d.Spans {
			if !s.DriftedAmbiguous {
				continue
			}
			if reconfirmKeyMatchesSpan(key, s) {
				matched = append(matched, i)
			}
		}
		return matched
	}

	// Legacy ID-less entry: allow migration ONLY when strictly ONE unresolved
	// ID-less drifted-ambiguous span exists in the same session/delete epoch.
	var idless []int
	for i, s := range d.Spans {
		if !s.DriftedAmbiguous || strings.TrimSpace(s.QueueID) != "" {
			continue
		}
		if key.SessionID != "" && strings.TrimSpace(s.SessionID) != "" && strings.TrimSpace(s.SessionID) != key.SessionID {
			continue
		}
		spanKey := s.reconfirmKey()
		if key.HasSessionEpoch || key.SessionEpoch != 0 {
			if !(spanKey.HasSessionEpoch || spanKey.SessionEpoch != 0) || spanKey.SessionEpoch != key.SessionEpoch {
				continue
			}
		}
		if key.HasDeleteEpoch || key.DeleteEpoch != 0 {
			if !(spanKey.HasDeleteEpoch || spanKey.DeleteEpoch != 0) || spanKey.DeleteEpoch != key.DeleteEpoch {
				continue
			}
		}
		idless = append(idless, i)
	}
	if len(idless) == 1 && d.Spans[idless[0]].OriginalText == legacyText {
		return idless
	}
	return nil
}

// ResolveAmbiguityByKey clears drifted ambiguity ONLY on spans matching the
// exact ReconfirmKey (recording durable resolution in ResolvedReconfirmKeys
// ONLY after matching succeeds so a failed/stale key never mutates document
// resolution state).
func (d *ComposerDocument) ResolveAmbiguityByKey(key ReconfirmKey, legacyText string) bool {
	if d == nil {
		return false
	}
	key.SessionID = strings.TrimSpace(key.SessionID)
	key.QueueID = strings.TrimSpace(key.QueueID)
	matched := d.matchingDriftedAmbiguousSpans(key, legacyText)
	if len(matched) == 0 {
		return false
	}
	if key.QueueID != "" || (key.HasSegmentID && key.SegmentID != 0) {
		d.markReconfirmKeyResolved(key)
	}
	for _, idx := range matched {
		s := &d.Spans[idx]
		d.markReconfirmKeyResolved(s.reconfirmKey())
		s.DriftedAmbiguous = false
		if s.State == ComposerSpanAmbiguous {
			s.State = ComposerSpanDeleted
			s.Start, s.End = -1, -1
		}
	}
	d.Revision++
	return true
}

// ResolveAmbiguity clears any drifted ambiguity block matching queueID strictly
// by identity (falling back to single-unique legacy ID-less matching ONLY when
// queueID is empty).
func (d *ComposerDocument) ResolveAmbiguity(queueID, text string) {
	if d == nil {
		return
	}
	d.ResolveAmbiguityByKey(ReconfirmKey{
		SessionID:       d.SessionKey.SessionID,
		SessionEpoch:    d.SessionKey.SessionEpoch,
		HasSessionEpoch: d.SessionKey.SessionEpoch != 0,
		DeleteEpoch:     d.SessionKey.DeleteEpoch,
		HasDeleteEpoch:  d.SessionKey.ManagerInstance != 0 || d.SessionKey.DeleteEpoch != 0,
		QueueID:         strings.TrimSpace(queueID),
	}, text)
}

// SendSnapshot captures an immutable post-reconcile snapshot of the composer
// payload for one-shot consumption by submitAIComposer/sendRawAIPrompt.
func (d *ComposerDocument) SendSnapshot() ComposerSendSnapshot {
	if d == nil {
		return ComposerSendSnapshot{}
	}
	return ComposerSendSnapshot{
		SessionKey:   d.SessionKey,
		Revision:     d.Revision,
		Prompt:       strings.TrimSpace(d.Text),
		RawText:      d.Text,
		Attachments:  d.LiveAttachments(),
		HasAmbiguous: d.HasDriftedAmbiguity(),
	}
}

func (d *ComposerDocument) spanBySegmentID(segID uint64) *ComposerSpan {
	for i := range d.Spans {
		if d.Spans[i].SegmentID == segID {
			return &d.Spans[i]
		}
	}
	return nil
}

func (d *ComposerDocument) markSpanHadAutoSep(segID uint64) {
	if segID == 0 {
		return
	}
	if s := d.spanBySegmentID(segID); s != nil {
		s.HadAutoSep = true
	}
}

func (d *ComposerDocument) rebindSeparators() {
	for i := range d.Separators {
		sep := &d.Separators[i]
		if sep.Active {
			if sep.Start >= 0 && sep.End <= len(d.Text) && sep.End >= sep.Start && d.Text[sep.Start:sep.End] == sep.Text {
				continue
			}
			sep.Active = false
		}
		// Re-bind an auto-separator if its owning adjacent spans survived verbatim
		// with the exact original separator text between them.
		if sep.OwnerBeforeID != 0 && sep.OwnerAfterID != 0 {
			sb := d.spanBySegmentID(sep.OwnerBeforeID)
			sa := d.spanBySegmentID(sep.OwnerAfterID)
			if sb != nil && sa != nil &&
				sb.State == ComposerSpanIntact && sa.State == ComposerSpanIntact &&
				sb.End >= 0 && sa.Start == sb.End+len(sep.Text) &&
				sa.Start <= len(d.Text) && d.Text[sb.End:sa.Start] == sep.Text {
				sep.Start = sb.End
				sep.End = sa.Start
				sep.Active = true
			}
		} else if sep.OwnerBeforeID != 0 && sep.OwnerAfterID == 0 {
			sb := d.spanBySegmentID(sep.OwnerBeforeID)
			if sb != nil && sb.State == ComposerSpanIntact &&
				sb.End >= 0 && sb.End+len(sep.Text) <= len(d.Text) &&
				d.Text[sb.End:sb.End+len(sep.Text)] == sep.Text {
				sep.Start = sb.End
				sep.End = sb.End + len(sep.Text)
				sep.Active = true
			}
		}
	}
}

func (d *ComposerDocument) updateSeparatorsForRangeEdit(editStart, oldEnd, newEnd int) {
	delta := newEnd - oldEnd
	var extra []ComposerSeparator
	for i := range d.Separators {
		sep := &d.Separators[i]
		if !sep.Active {
			continue
		}
		switch {
		case oldEnd <= sep.Start:
			sep.Start += delta
			sep.End += delta
			if sep.Start < 0 || sep.End > len(d.Text) || d.Text[sep.Start:sep.End] != sep.Text {
				sep.Active = false
			}
		case editStart >= sep.End:
			if sep.End > len(d.Text) || d.Text[sep.Start:sep.End] != sep.Text {
				sep.Active = false
			}
		case sep.Text == "\n\n" && editStart == sep.Start+1 && oldEnd == sep.Start+1 && newEnd > editStart:
			// User inserted text between the two newlines of an auto-inserted "\n\n":
			// split into two single-newline separators adjacent to the before/after spans.
			d.markSpanHadAutoSep(sep.OwnerBeforeID)
			d.markSpanHadAutoSep(sep.OwnerAfterID)
			afterID := sep.OwnerAfterID
			sep.End = sep.Start + 1
			sep.Text = "\n"
			sep.OwnerAfterID = 0
			if sep.End > len(d.Text) || d.Text[sep.Start:sep.End] != "\n" {
				sep.Active = false
			}
			if newEnd+1 <= len(d.Text) && d.Text[newEnd:newEnd+1] == "\n" {
				d.NextSepID++
				extra = append(extra, ComposerSeparator{
					ID:           d.NextSepID,
					Start:        newEnd,
					End:          newEnd + 1,
					Text:         "\n",
					OwnerAfterID: afterID,
					Active:       true,
				})
			}
		case sep.Text == "\n\n" && editStart >= sep.Start && oldEnd <= sep.End && newEnd == editStart && (oldEnd-editStart) == 1:
			// User deleted one newline out of an auto-inserted "\n\n".
			sep.End = sep.Start + 1
			sep.Text = "\n"
			if sep.End > len(d.Text) || d.Text[sep.Start:sep.End] != "\n" {
				sep.Active = false
			}
		default:
			d.markSpanHadAutoSep(sep.OwnerBeforeID)
			d.markSpanHadAutoSep(sep.OwnerAfterID)
			sep.Active = false
		}
	}
	if len(extra) > 0 {
		d.Separators = append(d.Separators, extra...)
	}
	d.rebindSeparators()
}

func (d *ComposerDocument) tryReattachTombstones(changedStart, changedEnd int, occupied [][2]int) {
	if changedEnd <= changedStart || len(d.Spans) == 0 {
		return
	}
	// Expand search window to full lines overlapping [changedStart, changedEnd).
	winStart := changedStart
	for winStart > 0 && d.Text[winStart-1] != '\n' {
		winStart--
	}
	winEnd := changedEnd
	for winEnd < len(d.Text) && d.Text[winEnd] != '\n' {
		winEnd++
	}
	for i := range d.Spans {
		s := &d.Spans[i]
		if (s.State != ComposerSpanEdited && s.State != ComposerSpanDeleted) || strings.TrimSpace(s.OriginalText) == "" {
			continue
		}
		if d.isSpanReconfirmResolved(*s) {
			continue
		}
		// Expand search bounds if OriginalText itself spans multiple lines.
		searchFrom, searchTo := winStart, winEnd
		if strings.ContainsRune(s.OriginalText, '\n') {
			searchFrom = max(0, changedStart-len(s.OriginalText))
			for searchFrom > 0 && d.Text[searchFrom-1] != '\n' {
				searchFrom--
			}
			searchTo = min(len(d.Text), changedEnd+len(s.OriginalText))
			for searchTo < len(d.Text) && d.Text[searchTo] != '\n' {
				searchTo++
			}
		}
		pos := searchFrom
		for pos <= searchTo-len(s.OriginalText) {
			ms, me, ok := findBoundedSegmentInRange(d.Text, pos, searchTo, s.OriginalText, occupied)
			if !ok {
				break
			}
			// Require overlap with the newly inserted/modified bytes so deleting one
			// copy never steals an untouched pre-existing user copy of identical text.
			if ms < changedEnd && me > changedStart {
				s.State = ComposerSpanIntact
				s.Start = ms
				s.End = me
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
				occupied = append(occupied, [2]int{ms, me})
				break
			}
			pos = ms + 1
		}
	}
}

// ApplyEdit applies an explicit UTF-8 byte-range replacement [start, end) -> insert
// to the document, recording a full reversible undo snapshot and updating all
// recovered spans and auto-inserted separators accurately.
func (d *ComposerDocument) ApplyEdit(start, end int, insert string, reason ComposerEditReason) {
	if d == nil {
		return
	}
	if start > end {
		start, end = end, start
	}
	start = clampUTF8ByteOffset(d.Text, start)
	end = clampUTF8ByteOffset(d.Text, end)
	oldSlice := d.Text[start:end]
	if oldSlice == insert {
		return
	}
	newText := d.Text[:start] + insert + d.Text[end:]
	newEnd := start + len(insert)
	delta := newEnd - end

	if reason != ComposerEditUndo && reason != ComposerEditRedo && reason != ComposerEditReconcile {
		d.pushUndo(reason, start, end, newEnd, oldSlice, insert)
	}
	d.Text = newText
	d.Revision++

	var occupied [][2]int
	var coveredIdxs []int
	for i := range d.Spans {
		s := &d.Spans[i]
		if (s.State != ComposerSpanIntact && s.State != ComposerSpanAmbiguous) || s.Start < 0 || s.End < s.Start {
			continue
		}
		switch {
		case end <= s.Start:
			ns, ne := s.Start+delta, s.End+delta
			if ns >= 0 && ne <= len(d.Text) && d.Text[ns:ne] == s.OriginalText {
				s.Start, s.End = ns, ne
				occupied = append(occupied, [2]int{ns, ne})
			} else {
				s.State = ComposerSpanEdited
				s.Start, s.End = -1, -1
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
			}
		case start >= s.End:
			if s.End <= len(d.Text) && d.Text[s.Start:s.End] == s.OriginalText {
				occupied = append(occupied, [2]int{s.Start, s.End})
			} else {
				s.State = ComposerSpanEdited
				s.Start, s.End = -1, -1
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
			}
		case start <= s.Start && end >= s.End:
			coveredIdxs = append(coveredIdxs, i)
		default:
			// Edit strictly intersected this span: user modified it.
			s.State = ComposerSpanEdited
			s.Start, s.End = -1, -1
			s.DriftedAmbiguous = false
			s.TextVersion = d.Revision
		}
	}
	for _, idx := range coveredIdxs {
		s := &d.Spans[idx]
		if insert != "" {
			if ms, me, ok := findBoundedSegmentInRange(d.Text, start, newEnd, s.OriginalText, occupied); ok {
				s.Start, s.End = ms, me
				s.State = ComposerSpanIntact
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
				occupied = append(occupied, [2]int{ms, me})
				continue
			}
			s.State = ComposerSpanEdited
		} else {
			s.State = ComposerSpanDeleted
		}
		s.Start, s.End = -1, -1
		s.DriftedAmbiguous = false
		s.TextVersion = d.Revision
	}
	if insert != "" && reason != ComposerEditReconcile && reason != ComposerEditConfirm {
		d.tryReattachTombstones(start, newEnd, occupied)
	}
	d.updateSeparatorsForRangeEdit(start, end, newEnd)
}

// ApplyRuneEdit converts rune offsets [rStart, rEnd) to UTF-8 byte offsets and
// applies ApplyEdit.
func (d *ComposerDocument) ApplyRuneEdit(rStart, rEnd int, insert string, reason ComposerEditReason) {
	if d == nil {
		return
	}
	bStart, bEnd := runeRangeToByteRange(d.Text, rStart, rEnd)
	d.ApplyEdit(bStart, bEnd, insert, reason)
}

func (d *ComposerDocument) restoreSnapshot(snap ComposerHistorySnapshot, restoreAttachmentsFull bool) {
	d.Text = snap.Text
	d.Spans = cloneComposerSpans(snap.Spans)
	d.Separators = cloneComposerSeparators(snap.Separators)
	if restoreAttachmentsFull {
		d.Attachments = cloneComposerAttachments(snap.Attachments)
	} else {
		// Text-widget undo/redo must not resurrect attachment chips explicitly
		// removed by clicking chip X, while restoring RecoveredOwners on chips
		// that are still attached.
		for i := range d.Attachments {
			cur := &d.Attachments[i]
			var matched *ComposerAttachment
			for j := range snap.Attachments {
				if snap.Attachments[j].InstanceID == cur.InstanceID {
					matched = &snap.Attachments[j]
					break
				}
			}
			if matched == nil {
				for j := range snap.Attachments {
					if contextAttachmentSamePayload(snap.Attachments[j].Current, cur.Current) {
						matched = &snap.Attachments[j]
						break
					}
				}
			}
			if matched != nil {
				for _, owner := range matched.RecoveredOwners {
					already := false
					for _, ex := range cur.RecoveredOwners {
						if ex.SegmentID == owner.SegmentID && ex.OrigIndex == owner.OrigIndex {
							already = true
							break
						}
					}
					if !already {
						cur.RecoveredOwners = append(cur.RecoveredOwners, owner)
					}
				}
			}
		}
	}
	d.applyDurableReconfirmResolutions()
	d.Revision++
}

// UndoEdit steps one entry back on the document's Undo stack, restoring exact
// text, spans, separators, and attachment ownership.
func (d *ComposerDocument) UndoEdit() bool {
	if d == nil || len(d.Undo) == 0 {
		return false
	}
	top := d.Undo[len(d.Undo)-1]
	d.Undo = d.Undo[:len(d.Undo)-1]
	d.Redo = append(d.Redo, d.snapshotState(ComposerEditUndo, 0, len(d.Text), len(top.Text), d.Text, top.Text))
	d.restoreSnapshot(top, true)
	return true
}

// RedoEdit re-applies one entry from the document's Redo stack.
func (d *ComposerDocument) RedoEdit() bool {
	if d == nil || len(d.Redo) == 0 {
		return false
	}
	top := d.Redo[len(d.Redo)-1]
	d.Redo = d.Redo[:len(d.Redo)-1]
	d.Undo = append(d.Undo, d.snapshotState(ComposerEditRedo, 0, len(d.Text), len(top.Text), d.Text, top.Text))
	d.restoreSnapshot(top, true)
	return true
}

func (d *ComposerDocument) trySelectionDerivedEdit(newText string, sel *composerSelectionTransition) bool {
	if sel == nil || !sel.WidgetEdited || !sel.HasPrev {
		return false
	}
	oldText := d.Text
	p0 := clampUTF8ByteOffset(oldText, sel.PrevStart)
	p1 := clampUTF8ByteOffset(oldText, sel.PrevEnd)
	if p0 > p1 {
		p0, p1 = p1, p0
	}
	if p0 < p1 {
		if oldText[:p0]+oldText[p1:] == newText {
			d.ApplyEdit(p0, p1, "", ComposerEditUserInput)
			return true
		}
		if sel.HasCur {
			c1 := clampUTF8ByteOffset(newText, sel.CurEnd)
			if c1 >= p0 && c1 <= len(newText) &&
				strings.HasPrefix(newText, oldText[:p0]) &&
				strings.HasSuffix(newText, oldText[p1:]) &&
				p0+len(oldText)-p1 <= len(newText) &&
				oldText[:p0]+newText[p0:c1]+oldText[p1:] == newText {
				d.ApplyEdit(p0, p1, newText[p0:c1], ComposerEditUserInput)
				return true
			}
		}
		return false
	}
	// Collapsed caret edit.
	if !sel.HasCur || sel.CurStart != sel.CurEnd {
		return false
	}
	c1 := clampUTF8ByteOffset(newText, sel.CurEnd)
	if c1 > p0 && len(newText)-len(oldText) == c1-p0 &&
		oldText[:p0] == newText[:p0] && oldText[p0:] == newText[c1:] {
		d.ApplyEdit(p0, p0, newText[p0:c1], ComposerEditUserInput)
		return true
	}
	if c1 < p0 && len(oldText)-len(newText) == p0-c1 &&
		oldText[:c1] == newText[:c1] && oldText[p0:] == newText[c1:] {
		d.ApplyEdit(c1, p0, "", ComposerEditUserInput)
		return true
	}
	if c1 == p0 && len(newText) < len(oldText) {
		delLen := len(oldText) - len(newText)
		if p0+delLen <= len(oldText) && oldText[:p0] == newText[:p0] && oldText[p0+delLen:] == newText[p0:] {
			d.ApplyEdit(p0, p0+delLen, "", ComposerEditUserInput)
			return true
		}
	}
	return false
}

func (d *ComposerDocument) spanOwnershipKey(s ComposerSpan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%s|%t|%t|%t|%d|%d|%s|%s|%d|%s|%d|%t|%t|%s|%s|%t|%s|%t|%t|%d|%t|%t|%s|%s|%s|%s|%s|%t",
		s.SessionID, s.TargetID, s.RunID,
		s.Origin.HasOrigin, s.Origin.FromQueuedOrigin, s.Origin.MissingAtQueue,
		s.Origin.SessionEpoch, s.Origin.DelEpoch, s.Origin.BackendID, s.Origin.BackendKind, s.Origin.BackendGen,
		s.Origin.Model, s.Origin.ContextEpoch, s.Origin.ContextEpochCaptured, s.Origin.HasPolicySnapshot,
		s.Origin.Mode, s.Origin.Approval, s.Origin.ForceReadOnly,
		s.Origin.ScopeRoot, s.Origin.FollowActiveFile, s.Origin.HasScopeEpoch, s.Origin.ScopeEpoch,
		s.Origin.Writable, s.Origin.IsWorktree,
		s.Origin.Workdir, s.Origin.RepoRoot, s.Origin.WorktreeGitDir, s.Origin.WorktreeInstanceID,
		s.Origin.WorktreeBranch, s.Origin.WorktreeDetached,
	)
	if s.Origin.HasBackendInst && s.Origin.BackendInst != nil {
		fmt.Fprintf(&b, "|inst=%p", s.Origin.BackendInst)
	}
	if s.Origin.Scope.Captured {
		fmt.Fprintf(&b, "|scope=%s:%d", s.Origin.Scope.EffectiveRoot, s.Origin.Scope.RootsVersion)
		for _, r := range s.Origin.Scope.AllowedRoots {
			fmt.Fprintf(&b, "|root=%s:%s", r.RootID, r.CanonDir)
		}
	}
	for _, att := range d.Attachments {
		for _, own := range att.RecoveredOwners {
			if own.SegmentID == s.SegmentID {
				fmt.Fprintf(&b, "|att=%d:%s:%d", att.InstanceID, own.QueueID, own.OrigIndex)
			}
		}
	}
	return b.String()
}

// SyncFromText reconciles ComposerDocument with a replacement text observed
// from the UI widget or a direct field mutation.
//  1. If newText matches a snapshot in Undo/Redo history, exact historical
//     spans and separators are restored immediately.
//  2. If the widget reported a genuine edit with selection evidence, an exact
//     ApplyEdit is performed.
//  3. Otherwise, minimal UTF-8-aligned diff analysis detects genuine ownership
//     ambiguity (marking disagreeing spans ComposerSpanAmbiguous without
//     destroying visible text), snaps split span boundaries for reordered/moved
//     items, preserves inline-surrounded recovered spans, and re-associates
//     tombstoned spans whose OriginalText re-appeared in the modified region.
func (d *ComposerDocument) SyncFromText(newText string, sel *composerSelectionTransition) {
	if d == nil || d.Text == newText {
		return
	}
	if len(d.Spans) == 0 && len(d.Undo) == 0 && len(d.Redo) == 0 {
		d.Text = newText
		d.Revision++
		return
	}

	// 1. History / Undo-Redo exact text restoration (never rolling back past a
	// system ComposerEditRestore boundary via text-only widget sync).
	for i := len(d.Undo) - 1; i >= 0; i-- {
		if d.Undo[i].Reason == ComposerEditRestore {
			break
		}
		if d.Undo[i].Text == newText {
			matched := d.Undo[i]
			d.Redo = append(d.Redo, d.snapshotState(ComposerEditFrameSync, 0, len(d.Text), len(newText), d.Text, newText))
			d.Undo = d.Undo[:i]
			d.restoreSnapshot(matched, false)
			return
		}
	}
	for i := len(d.Redo) - 1; i >= 0; i-- {
		if d.Redo[i].Reason == ComposerEditRestore {
			break
		}
		if d.Redo[i].Text == newText {
			matched := d.Redo[i]
			d.Undo = append(d.Undo, d.snapshotState(ComposerEditFrameSync, 0, len(d.Text), len(newText), d.Text, newText))
			d.Redo = d.Redo[:i]
			d.restoreSnapshot(matched, false)
			return
		}
	}

	// 2. Selection-derived exact edit when the TextArea widget actually edited.
	if d.trySelectionDerivedEdit(newText, sel) {
		return
	}

	// 3. Diff-based frame sync with UTF-8 boundary clamping and ambiguity detection.
	oldText := d.Text
	minLen := min(len(oldText), len(newText))
	maxLCP := 0
	for maxLCP < minLen && oldText[maxLCP] == newText[maxLCP] {
		maxLCP++
	}
	maxLCP = clampUTF8ByteOffset(oldText, maxLCP)
	for maxLCP > 0 && ((maxLCP < len(oldText) && !utf8.RuneStart(oldText[maxLCP])) || (maxLCP < len(newText) && !utf8.RuneStart(newText[maxLCP]))) {
		maxLCP--
	}
	maxLCS := 0
	for maxLCS < minLen && oldText[len(oldText)-1-maxLCS] == newText[len(newText)-1-maxLCS] {
		maxLCS++
	}
	for maxLCS > 0 && (!utf8.RuneStart(oldText[len(oldText)-maxLCS]) || !utf8.RuneStart(newText[len(newText)-maxLCS])) {
		maxLCS--
	}

	type alignCand struct {
		lcp int
		lcs int
	}
	var cands []alignCand
	addCand := func(lcp, lcs int) {
		if lcp < 0 || lcs < 0 || lcp+lcs > minLen {
			return
		}
		if lcp < len(oldText) && !utf8.RuneStart(oldText[lcp]) {
			return
		}
		if lcp < len(newText) && !utf8.RuneStart(newText[lcp]) {
			return
		}
		if lcs > 0 && (!utf8.RuneStart(oldText[len(oldText)-lcs]) || !utf8.RuneStart(newText[len(newText)-lcs])) {
			return
		}
		for _, ex := range cands {
			if ex.lcp == lcp && ex.lcs == lcs {
				return
			}
		}
		cands = append(cands, alignCand{lcp: lcp, lcs: lcs})
	}

	addCand(maxLCP, min(maxLCS, minLen-maxLCP))
	addCand(min(maxLCP, minLen-maxLCS), maxLCS)
	hasOverlap := maxLCP+maxLCS > minLen
	if hasOverlap {
		lo := minLen - maxLCS
		hi := maxLCP
		for _, s := range d.Spans {
			if (s.State != ComposerSpanIntact && s.State != ComposerSpanAmbiguous) || s.Start < 0 || s.End < s.Start {
				continue
			}
			for _, k := range []int{s.Start, s.End} {
				if k >= lo && k <= hi {
					addCand(k, minLen-k)
				}
			}
		}
		for _, sep := range d.Separators {
			if !sep.Active {
				continue
			}
			for _, k := range []int{sep.Start, sep.End} {
				if k >= lo && k <= hi {
					addCand(k, minLen-k)
				}
			}
		}
	}
	if len(cands) == 0 {
		cands = append(cands, alignCand{lcp: 0, lcs: 0})
	}

	type candEval struct {
		cand          alignCand
		partial       int
		preserved     int
		cleanCovered  int
		preservedSeps int
		spanPos       map[int][2]int // span index -> [newStart, newEnd] if preserved
		ownerSig      string
	}
	evalCand := func(c alignCand) candEval {
		eStart := c.lcp
		oEnd := len(oldText) - c.lcs
		nEnd := len(newText) - c.lcs
		delta := nEnd - oEnd
		ev := candEval{
			cand:    c,
			spanPos: make(map[int][2]int),
		}
		type ownerEntry struct {
			ns, ne int
			key    string
		}
		var owners []ownerEntry
		for i, s := range d.Spans {
			if (s.State != ComposerSpanIntact && s.State != ComposerSpanAmbiguous) || s.Start < 0 || s.End < s.Start {
				continue
			}
			switch {
			case oEnd <= s.Start:
				ns, ne := s.Start+delta, s.End+delta
				if ns >= 0 && ne <= len(newText) && newText[ns:ne] == s.OriginalText {
					ev.preserved++
					ev.spanPos[i] = [2]int{ns, ne}
					owners = append(owners, ownerEntry{ns: ns, ne: ne, key: d.spanOwnershipKey(s)})
				}
			case eStart >= s.End:
				if s.End <= len(newText) && newText[s.Start:s.End] == s.OriginalText {
					ev.preserved++
					ev.spanPos[i] = [2]int{s.Start, s.End}
					owners = append(owners, ownerEntry{ns: s.Start, ne: s.End, key: d.spanOwnershipKey(s)})
				}
			case eStart <= s.Start && oEnd >= s.End:
				ev.cleanCovered++
			default:
				ev.partial++
			}
		}
		for _, sep := range d.Separators {
			if !sep.Active {
				continue
			}
			if oEnd <= sep.Start || eStart >= sep.End {
				ev.preservedSeps++
			}
		}
		slices.SortFunc(owners, func(a, b ownerEntry) int {
			if a.ns != b.ns {
				if a.ns < b.ns {
					return -1
				}
				return 1
			}
			if a.ne != b.ne {
				if a.ne < b.ne {
					return -1
				}
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		var sig strings.Builder
		for _, o := range owners {
			fmt.Fprintf(&sig, "[%d,%d)=%s;", o.ns, o.ne, o.key)
		}
		ev.ownerSig = sig.String()
		return ev
	}

	evals := make([]candEval, len(cands))
	for i, c := range cands {
		evals[i] = evalCand(c)
	}

	// Check for genuine ownership ambiguity across equal-cost minimal alignments
	// when a repeated substring causes maxLCP+maxLCS > minLen (e.g. deleting one
	// of two identical lines where one is recovered and one is user-owned).
	if hasOverlap {
		minPartial := math.MaxInt
		for _, ev := range evals {
			if ev.cand.lcp+ev.cand.lcs == minLen && ev.partial < minPartial {
				minPartial = ev.partial
			}
		}
		var minimal []candEval
		for _, ev := range evals {
			if ev.cand.lcp+ev.cand.lcs == minLen && ev.partial == minPartial {
				minimal = append(minimal, ev)
			}
		}
		ambiguous := false
		if len(minimal) >= 2 {
			firstSig := minimal[0].ownerSig
			for _, ev := range minimal[1:] {
				if ev.ownerSig != firstSig {
					ambiguous = true
					break
				}
			}
		}
		if ambiguous {
			// Push history BEFORE mutating so Undo still restores exact pre-edit spans.
			d.pushUndo(ComposerEditFrameSync, 0, len(oldText), len(newText), oldText, newText)
			d.Text = newText
			d.Revision++
			for i := range d.Spans {
				s := &d.Spans[i]
				if (s.State != ComposerSpanIntact && s.State != ComposerSpanAmbiguous) || s.Start < 0 || s.End < s.Start {
					continue
				}
				allPreserved := true
				anyPreserved := false
				samePos := true
				var chosenPos [2]int
				for _, ev := range minimal {
					pos, ok := ev.spanPos[i]
					if ok {
						if !anyPreserved {
							chosenPos = pos
						} else if pos != chosenPos {
							samePos = false
						}
						anyPreserved = true
					} else {
						allPreserved = false
					}
				}
				switch {
				case allPreserved && samePos:
					s.Start, s.End = chosenPos[0], chosenPos[1]
					s.TextVersion = d.Revision
				case anyPreserved:
					s.State = ComposerSpanAmbiguous
					s.Start, s.End = chosenPos[0], chosenPos[1]
					s.TextVersion = d.Revision
				default:
					s.State = ComposerSpanDeleted
					s.Start, s.End = -1, -1
					s.DriftedAmbiguous = false
					s.TextVersion = d.Revision
				}
			}
			for i := range d.Separators {
				if d.Separators[i].Active {
					d.markSpanHadAutoSep(d.Separators[i].OwnerBeforeID)
					d.markSpanHadAutoSep(d.Separators[i].OwnerAfterID)
					d.Separators[i].Active = false
				}
			}
			d.rebindSeparators()
			return
		}
	}

	bestEv := evals[0]
	for _, ev := range evals[1:] {
		better := false
		switch {
		case ev.partial != bestEv.partial:
			better = ev.partial < bestEv.partial
		case ev.preserved != bestEv.preserved:
			better = ev.preserved > bestEv.preserved
		case ev.cleanCovered != bestEv.cleanCovered:
			better = ev.cleanCovered > bestEv.cleanCovered
		case ev.preservedSeps != bestEv.preservedSeps:
			better = ev.preservedSeps > bestEv.preservedSeps
		default:
			better = ev.cand.lcp+ev.cand.lcs > bestEv.cand.lcp+bestEv.cand.lcs
		}
		if better {
			bestEv = ev
		}
	}

	editStart := bestEv.cand.lcp
	oldEditEnd := len(oldText) - bestEv.cand.lcs
	newEditEnd := len(newText) - bestEv.cand.lcs

	// Snap edit boundaries outward across any span whose interior was sliced
	// by shared prefix/suffix bytes (e.g. reordering "only-for-A17" and
	// "only-for-B17" shares "only-for-" and "17" inside both spans).
	snappedEditStart := editStart
	snappedOldEditEnd := oldEditEnd
	for _, s := range d.Spans {
		if (s.State != ComposerSpanIntact && s.State != ComposerSpanAmbiguous) || s.Start < 0 || s.End < s.Start {
			continue
		}
		if s.Start < snappedEditStart && snappedEditStart < s.End {
			snappedEditStart = s.Start
		}
		if s.Start < snappedOldEditEnd && snappedOldEditEnd < s.End {
			snappedOldEditEnd = s.End
		}
	}
	snappedNewEditEnd := newEditEnd + (snappedOldEditEnd - oldEditEnd)
	if snappedNewEditEnd > len(newText) {
		snappedNewEditEnd = len(newText)
	}
	if snappedNewEditEnd < snappedEditStart {
		snappedNewEditEnd = snappedEditStart
	}
	delta := snappedNewEditEnd - snappedOldEditEnd

	d.pushUndo(ComposerEditFrameSync, editStart, oldEditEnd, newEditEnd, oldText[editStart:oldEditEnd], newText[editStart:newEditEnd])
	d.Text = newText
	d.Revision++

	var occupied [][2]int
	var coveredIdxs []int
	wasPartialBeforeSnap := make(map[int]bool)
	for i := range d.Spans {
		s := &d.Spans[i]
		if (s.State != ComposerSpanIntact && s.State != ComposerSpanAmbiguous) || s.Start < 0 || s.End < s.Start {
			continue
		}
		switch {
		case snappedOldEditEnd <= s.Start:
			ns, ne := s.Start+delta, s.End+delta
			if ns >= 0 && ne <= len(d.Text) && d.Text[ns:ne] == s.OriginalText {
				s.Start, s.End = ns, ne
				occupied = append(occupied, [2]int{ns, ne})
			} else {
				s.State = ComposerSpanEdited
				s.Start, s.End = -1, -1
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
			}
		case snappedEditStart >= s.End:
			if s.End <= len(d.Text) && d.Text[s.Start:s.End] == s.OriginalText {
				occupied = append(occupied, [2]int{s.Start, s.End})
			} else {
				s.State = ComposerSpanEdited
				s.Start, s.End = -1, -1
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
			}
		default:
			if !(editStart <= s.Start && oldEditEnd >= s.End) {
				wasPartialBeforeSnap[i] = true
			}
			coveredIdxs = append(coveredIdxs, i)
		}
	}

	// Two-pass relocation inside [snappedEditStart, snappedNewEditEnd):
	// Pass 1 prefers strict newline-bounded occurrences; Pass 2 accepts inline
	// whitespace/word-bounded occurrences (e.g. "note only-for-A17\n...").
	var unmatched []int
	for _, idx := range coveredIdxs {
		s := &d.Spans[idx]
		if snappedNewEditEnd > snappedEditStart {
			if ms, me, ok := findSegmentInRange(d.Text, snappedEditStart, snappedNewEditEnd, s.OriginalText, occupied, false); ok {
				s.Start, s.End = ms, me
				s.State = ComposerSpanIntact
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
				occupied = append(occupied, [2]int{ms, me})
				continue
			}
		}
		unmatched = append(unmatched, idx)
	}
	for _, idx := range unmatched {
		s := &d.Spans[idx]
		if snappedNewEditEnd > snappedEditStart {
			if ms, me, ok := findSegmentInRange(d.Text, snappedEditStart, snappedNewEditEnd, s.OriginalText, occupied, true); ok {
				s.Start, s.End = ms, me
				s.State = ComposerSpanIntact
				s.DriftedAmbiguous = false
				s.TextVersion = d.Revision
				occupied = append(occupied, [2]int{ms, me})
				continue
			}
		}
		if wasPartialBeforeSnap[idx] || snappedNewEditEnd > snappedEditStart {
			s.State = ComposerSpanEdited
		} else {
			s.State = ComposerSpanDeleted
		}
		s.Start, s.End = -1, -1
		s.DriftedAmbiguous = false
		s.TextVersion = d.Revision
	}

	if snappedNewEditEnd > snappedEditStart {
		d.tryReattachTombstones(snappedEditStart, snappedNewEditEnd, occupied)
	}
	d.updateSeparatorsForRangeEdit(editStart, oldEditEnd, newEditEnd)
}

// SyncAttachmentsFromSlice reconciles ComposerDocument.Attachments with a live
// slice of attachments (handling tests or legacy callers that mutate
// a.ai.attachments directly), preserving existing ownership and marking newly
// introduced attachments as UserOwned.
func (d *ComposerDocument) SyncAttachmentsFromSlice(live []ai.ContextAttachment) {
	if d == nil {
		return
	}
	if len(live) == len(d.Attachments) {
		same := true
		for i := range live {
			if d.Attachments[i].Current != live[i] {
				same = false
				break
			}
		}
		if same {
			return
		}
	}
	used := make([]bool, len(d.Attachments))
	next := make([]ComposerAttachment, 0, len(live))
	for _, cur := range live {
		matchedIdx := -1
		for i, ex := range d.Attachments {
			if !used[i] && ex.Current == cur {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 {
			for i, ex := range d.Attachments {
				if !used[i] && contextAttachmentSamePayload(ex.Current, cur) {
					matchedIdx = i
					break
				}
			}
		}
		if matchedIdx >= 0 {
			used[matchedIdx] = true
			cp := d.Attachments[matchedIdx]
			cp.Current = cur
			cp.DisplayName = cur.Label
			cp.RecoveredOwners = slices.Clone(cp.RecoveredOwners)
			next = append(next, cp)
		} else {
			d.NextAttID++
			next = append(next, ComposerAttachment{
				InstanceID:  d.NextAttID,
				DisplayName: cur.Label,
				Current:     cur,
				UserOwned:   true,
			})
		}
	}
	d.Attachments = next
	d.Revision++
}

// AddUserAttachment adds or updates a user-owned attachment in the document.
// Returns an image cache key to invalidate when an existing image chip is
// replaced.
func (d *ComposerDocument) AddUserAttachment(att ai.ContextAttachment) string {
	if d == nil {
		return ""
	}
	d.pushUndo(ComposerEditUserInput, len(d.Text), len(d.Text), len(d.Text), "", "")
	for i := range d.Attachments {
		existing := d.Attachments[i].Current
		if (att.Kind == "file" || att.Kind == "dir") && existing.Kind == att.Kind && att.Path != "" && existing.Path != "" {
			if filepath.Clean(att.Path) == filepath.Clean(existing.Path) {
				if !contextAttachmentSamePayload(existing, att) {
					d.Attachments[i].RecoveredOwners = nil
				}
				d.Attachments[i].Current = att
				d.Attachments[i].DisplayName = att.Label
				d.Attachments[i].UserOwned = true
				d.Revision++
				return ""
			}
			continue
		}
		if att.Kind == "image" && existing.Kind == "image" {
			if chatImageKey(existing) != chatImageKey(att) {
				continue
			}
			if !contextAttachmentSamePayload(existing, att) {
				d.Attachments[i].RecoveredOwners = nil
			}
			d.Attachments[i].Current = att
			d.Attachments[i].DisplayName = att.Label
			d.Attachments[i].UserOwned = true
			d.Revision++
			return chatImageKey(att)
		}
		if existing.Kind == att.Kind && existing.Label == att.Label {
			if !contextAttachmentSamePayload(existing, att) {
				d.Attachments[i].RecoveredOwners = nil
			}
			d.Attachments[i].Current = att
			d.Attachments[i].DisplayName = att.Label
			d.Attachments[i].UserOwned = true
			d.Revision++
			return ""
		}
	}
	d.NextAttID++
	d.Attachments = append(d.Attachments, ComposerAttachment{
		InstanceID:  d.NextAttID,
		DisplayName: att.Label,
		Current:     att,
		UserOwned:   true,
	})
	d.Revision++
	return ""
}

// RemoveAttachmentAt removes the attachment chip at idx, recording a reversible
// undo snapshot.
func (d *ComposerDocument) RemoveAttachmentAt(idx int) (ai.ContextAttachment, bool) {
	if d == nil || idx < 0 || idx >= len(d.Attachments) {
		return ai.ContextAttachment{}, false
	}
	d.pushUndo(ComposerEditUserInput, len(d.Text), len(d.Text), len(d.Text), "", "")
	removed := d.Attachments[idx].Current
	d.Attachments = slices.Delete(d.Attachments, idx, idx+1)
	d.Revision++
	return removed, true
}

func mergeComposerAttachmentsForOwner(base []ComposerAttachment, nextAttID *uint64, src []ai.ContextAttachment, userOwned bool, ownerSegID uint64, ownerQueueID string) ([]ComposerAttachment, bool) {
	out := cloneComposerAttachments(base)
	ownerQID := strings.TrimSpace(ownerQueueID)
	normPath := func(raw string) string {
		p := nonEmptyFSPath(raw)
		if p == "" {
			return ""
		}
		return safeCleanWorktreePath(p)
	}
	for origIdx, att := range src {
		matchedIdx := -1
		labelCollides := false
		pathCollides := false
		attPath := normPath(att.Path)
		attImgPath := normPath(att.ImagePath)
		for i, existing := range out {
			if contextAttachmentSamePayload(existing.Current, att) {
				matchedIdx = i
				break
			}
			if strings.TrimSpace(existing.Current.Label) != "" && strings.TrimSpace(existing.Current.Label) == strings.TrimSpace(att.Label) {
				labelCollides = true
			}
			if attPath != "" && normPath(existing.Current.Path) == attPath {
				pathCollides = true
			}
			if attImgPath != "" && normPath(existing.Current.ImagePath) == attImgPath {
				pathCollides = true
			}
		}
		if matchedIdx >= 0 {
			if userOwned {
				out[matchedIdx].UserOwned = true
			}
			if ownerSegID != 0 {
				out[matchedIdx].RecoveredOwners = append(out[matchedIdx].RecoveredOwners, ComposerAttachmentOwner{
					SegmentID: ownerSegID,
					QueueID:   ownerQID,
					OrigIndex: origIdx,
					Original:  att,
				})
			}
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
		*nextAttID++
		slot := ComposerAttachment{
			InstanceID:  *nextAttID,
			DisplayName: cloned.Label,
			Current:     cloned,
			UserOwned:   userOwned,
		}
		if ownerSegID != 0 {
			slot.RecoveredOwners = []ComposerAttachmentOwner{{
				SegmentID: ownerSegID,
				QueueID:   ownerQID,
				OrigIndex: origIdx,
				Original:  att,
			}}
		}
		out = append(out, slot)
	}
	for _, att := range src {
		found := false
		for _, existing := range out {
			if contextAttachmentSamePayload(existing.Current, att) {
				found = true
				break
			}
		}
		if !found {
			return base, false
		}
	}
	return out, true
}

// RestoreRecoveredItems prepends one or more recovered queued prompts into the
// ComposerDocument with per-item provenance spans, auto-inserted separators,
// and independent attachment ownership.
func (d *ComposerDocument) RestoreRecoveredItems(sessionID string, items []RecoveredComposerItem) bool {
	if d == nil || len(items) == 0 {
		return true
	}
	sid := strings.TrimSpace(sessionID)

	type itemPlan struct {
		rec      RecoveredComposerItem
		segID    uint64
		text     string
		relStart int
		relEnd   int
		hasText  bool
	}
	type sepPlan struct {
		relStart      int
		relEnd        int
		text          string
		ownerBeforeID uint64
		ownerAfterID  uint64
	}

	simAtts := cloneComposerAttachments(d.Attachments)
	simNextAttID := d.NextAttID
	simNextSegID := d.NextSegmentID
	plans := make([]itemPlan, 0, len(items))
	var seps []sepPlan
	var prefixBuf strings.Builder
	var lastTextSegID uint64

	for _, rawRec := range items {
		q := rawRec.Item
		q.Attachments = slices.Clone(rawRec.Item.Attachments)
		if strings.TrimSpace(q.Text) == "" && len(q.Attachments) == 0 {
			continue
		}
		simNextSegID++
		segID := simNextSegID
		rec := rawRec
		rec.Item = q
		plan := itemPlan{rec: rec, segID: segID, relStart: -1, relEnd: -1}
		if len(q.Attachments) > 0 {
			merged, ok := mergeComposerAttachmentsForOwner(simAtts, &simNextAttID, q.Attachments, false, segID, q.ID)
			if !ok {
				return false
			}
			simAtts = merged
		}
		if strings.TrimSpace(q.Text) != "" {
			if prefixBuf.Len() > 0 {
				sepStart := prefixBuf.Len()
				prefixBuf.WriteString("\n\n")
				seps = append(seps, sepPlan{
					relStart:      sepStart,
					relEnd:        prefixBuf.Len(),
					text:          "\n\n",
					ownerBeforeID: lastTextSegID,
					ownerAfterID:  segID,
				})
			}
			plan.relStart = prefixBuf.Len()
			prefixBuf.WriteString(q.Text)
			plan.relEnd = prefixBuf.Len()
			plan.text = q.Text
			plan.hasText = true
			lastTextSegID = segID
		}
		plans = append(plans, plan)
	}
	if len(plans) == 0 {
		return true
	}

	prefix := prefixBuf.String()
	oldText := d.Text
	hadNonEmptyExisting := strings.TrimSpace(oldText) != ""
	d.pushUndo(ComposerEditRestore, 0, 0, len(prefix), "", prefix)
	d.NextSegmentID = simNextSegID
	d.NextAttID = simNextAttID
	d.Attachments = simAtts

	if prefix != "" {
		if !hadNonEmptyExisting {
			for i := range d.Spans {
				if d.Spans[i].State == ComposerSpanIntact || d.Spans[i].State == ComposerSpanAmbiguous {
					d.Spans[i].State = ComposerSpanDeleted
					d.Spans[i].Start, d.Spans[i].End = -1, -1
					d.Spans[i].DriftedAmbiguous = false
				}
			}
			for i := range d.Separators {
				d.Separators[i].Active = false
			}
			d.Text = prefix
		} else {
			shift := len(prefix) + 1
			for i := range d.Spans {
				s := &d.Spans[i]
				if (s.State == ComposerSpanIntact || s.State == ComposerSpanAmbiguous) && s.Start >= 0 && s.End >= s.Start {
					s.Start += shift
					s.End += shift
				}
			}
			for i := range d.Separators {
				sep := &d.Separators[i]
				if sep.Active {
					sep.Start += shift
					sep.End += shift
				}
			}
			d.Text = prefix + "\n" + oldText
			// Track the auto-inserted "\n" separating the restored prefix from
			// existing composer text (user draft or previously recalled item).
			var firstExistingSpanID uint64
			for _, s := range d.Spans {
				if (s.State == ComposerSpanIntact || s.State == ComposerSpanAmbiguous) && s.Start == shift {
					firstExistingSpanID = s.SegmentID
					break
				}
			}
			seps = append(seps, sepPlan{
				relStart:      len(prefix),
				relEnd:        len(prefix) + 1,
				text:          "\n",
				ownerBeforeID: lastTextSegID,
				ownerAfterID:  firstExistingSpanID,
			})
		}
	}
	d.Revision++

	for _, sp := range seps {
		d.NextSepID++
		d.Separators = append(d.Separators, ComposerSeparator{
			ID:            d.NextSepID,
			Start:         sp.relStart,
			End:           sp.relEnd,
			Text:          sp.text,
			OwnerBeforeID: sp.ownerBeforeID,
			OwnerAfterID:  sp.ownerAfterID,
			Active:        true,
		})
	}
	for _, plan := range plans {
		state := ComposerSpanDeleted
		if plan.hasText {
			state = ComposerSpanIntact
		}
		hasAutoSep := false
		for _, sp := range seps {
			if sp.ownerBeforeID == plan.segID || sp.ownerAfterID == plan.segID {
				hasAutoSep = true
				break
			}
		}
		d.Spans = append(d.Spans, ComposerSpan{
			SegmentID:    plan.segID,
			QueueID:      strings.TrimSpace(plan.rec.Item.ID),
			SessionID:    sid,
			TargetID:     strings.TrimSpace(plan.rec.TargetID),
			RunID:        strings.TrimSpace(plan.rec.RunID),
			Origin:       plan.rec.Origin,
			Item:         plan.rec.Item,
			OriginalText: plan.text,
			Start:        plan.relStart,
			End:          plan.relEnd,
			State:        state,
			TextVersion:  d.Revision,
			HadAutoSep:   hasAutoSep,
		})
	}
	return true
}

func (d *ComposerDocument) hasAttachmentsForSpan(segID uint64) bool {
	if d == nil || segID == 0 {
		return false
	}
	for _, att := range d.Attachments {
		for _, own := range att.RecoveredOwners {
			if own.SegmentID == segID {
				return true
			}
		}
	}
	return false
}

// collectAndStripSpanAttachments returns the original attachments still present
// in the composer for segID (sorted in original order), removes segID from
// every attachment's owner list, and strips attachments that have neither
// UserOwned nor any remaining recovered owners.
func (d *ComposerDocument) collectAndStripSpanAttachments(segID uint64) []ai.ContextAttachment {
	if d == nil || segID == 0 {
		return nil
	}
	var owned []ComposerAttachmentOwner
	kept := d.Attachments[:0]
	for _, att := range d.Attachments {
		filteredOwners := att.RecoveredOwners[:0]
		for _, own := range att.RecoveredOwners {
			if own.SegmentID == segID {
				owned = append(owned, own)
				continue
			}
			filteredOwners = append(filteredOwners, own)
		}
		if len(filteredOwners) == 0 {
			att.RecoveredOwners = nil
		} else {
			att.RecoveredOwners = filteredOwners
		}
		if att.UserOwned || len(att.RecoveredOwners) > 0 {
			kept = append(kept, att)
		}
	}
	if len(kept) == 0 {
		d.Attachments = nil
	} else {
		d.Attachments = kept
	}
	if len(owned) == 0 {
		return nil
	}
	slices.SortStableFunc(owned, func(x, y ComposerAttachmentOwner) int {
		if x.OrigIndex < y.OrigIndex {
			return -1
		}
		if x.OrigIndex > y.OrigIndex {
			return 1
		}
		return 0
	})
	out := make([]ai.ContextAttachment, len(owned))
	for i, o := range owned {
		out[i] = o.Original
	}
	return out
}

// stripSpanAtIndex strips the intact span at spanIdx along with ONLY its own
// auto-inserted separator (preserving all user-typed newlines and shifting
// remaining spans and separators cleanly).
func (d *ComposerDocument) stripSpanAtIndex(spanIdx int) bool {
	if d == nil || spanIdx < 0 || spanIdx >= len(d.Spans) {
		return false
	}
	span := &d.Spans[spanIdx]
	if span.State != ComposerSpanIntact || strings.TrimSpace(span.OriginalText) == "" {
		return false
	}
	start, end := span.Start, span.End
	text := d.Text
	if start < 0 || end < start || end > len(text) || text[start:end] != span.OriginalText {
		return false
	}

	sepBeforeIdx, sepAfterIdx := -1, -1
	for i := range d.Separators {
		sep := d.Separators[i]
		if !sep.Active || sep.Start < 0 || sep.End > len(text) || text[sep.Start:sep.End] != sep.Text {
			continue
		}
		if sep.End == start {
			sepBeforeIdx = i
		}
		if sep.Start == end {
			sepAfterIdx = i
		}
	}

	rmStart, rmEnd := start, end
	switch {
	case start == 0 && end == len(text):
		rmStart, rmEnd = 0, len(text)
	case sepBeforeIdx >= 0 && sepAfterIdx >= 0:
		sb := d.Separators[sepBeforeIdx]
		sa := d.Separators[sepAfterIdx]
		if len(sb.Text) >= len(sa.Text) && sb.Start > 0 {
			rmStart = sb.Start
		} else {
			rmEnd = sa.End
		}
	case sepAfterIdx >= 0:
		sa := d.Separators[sepAfterIdx]
		if start == 0 || text[start-1] == '\n' {
			rmEnd = sa.End
		} else if sa.End < len(text) && text[sa.End] != '\n' {
			// Keep a single newline between non-newline inline text before the
			// span and the next line after the separator.
			if len(sa.Text) > 1 {
				rmEnd = end + len(sa.Text) - 1
			}
		} else {
			rmEnd = sa.End
		}
	case sepBeforeIdx >= 0:
		sb := d.Separators[sepBeforeIdx]
		if end == len(text) || text[end] == '\n' {
			rmStart = sb.Start
		} else if sb.Start > 0 && text[sb.Start-1] != '\n' {
			if len(sb.Text) > 1 {
				rmStart = sb.Start + 1
			}
		} else {
			rmStart = sb.Start
		}
	case span.HadAutoSep:
		// Auto-separator was invalidated by a reorder/multi-region edit;
		// collapse at most ONE single adjacent newline.
		switch {
		case start == 0 && end < len(text) && text[end] == '\n':
			rmEnd = end + 1
		case end == len(text) && start > 0 && text[start-1] == '\n':
			rmStart = start - 1
		case start > 0 && text[start-1] == '\n' && end < len(text) && text[end] == '\n':
			rmStart = start - 1
		}
	default:
		// Span never had an auto-inserted separator: never eat user-typed newlines.
		rmStart, rmEnd = start, end
	}

	delta := rmEnd - rmStart
	d.Text = text[:rmStart] + text[rmEnd:]
	d.Revision++

	for i := range d.Spans {
		if i == spanIdx {
			continue
		}
		other := &d.Spans[i]
		if (other.State == ComposerSpanIntact || other.State == ComposerSpanAmbiguous) && other.Start >= rmEnd {
			other.Start -= delta
			other.End -= delta
		}
	}
	for i := range d.Separators {
		sep := &d.Separators[i]
		if !sep.Active {
			continue
		}
		switch {
		case sep.Start >= rmStart && sep.End <= rmEnd:
			sep.Active = false
		case sep.Start >= rmEnd:
			sep.Start -= delta
			sep.End -= delta
		case sep.End <= rmStart:
			// Unchanged.
		case sep.Start < rmStart && sep.End > rmStart && sep.End <= rmEnd:
			// Trimmed trailing part of separator.
			rem := rmStart - sep.Start
			sep.End = rmStart
			sep.Text = sep.Text[:rem]
			if rem == 0 {
				sep.Active = false
			}
		case sep.Start >= rmStart && sep.Start < rmEnd && sep.End > rmEnd:
			// Trimmed leading part of separator.
			rem := sep.End - rmEnd
			sep.Start = rmStart
			sep.End = rmStart + rem
			sep.Text = sep.Text[len(sep.Text)-rem:]
			if rem == 0 {
				sep.Active = false
			}
		default:
			sep.Active = false
		}
	}

	span.State = ComposerSpanDeleted
	span.Start, span.End = -1, -1
	span.DriftedAmbiguous = false
	span.TextVersion = d.Revision
	return true
}

func (d *ComposerDocument) clearAll(reason ComposerEditReason) {
	if d == nil {
		return
	}
	d.Text = ""
	d.Spans = nil
	d.Separators = nil
	d.Attachments = nil
	d.Undo = nil
	d.Redo = nil
	d.ResolvedReconfirmKeys = nil
	d.LastSelStart = -1
	d.LastSelEnd = -1
	d.HasLastSel = false
	d.Revision++
}

func addPendingReconfirmEntriesIdempotent(mgr *ai.Manager, sessionID string, items ...ai.QueuedPrompt) {
	sid := strings.TrimSpace(sessionID)
	if mgr == nil || sid == "" || len(items) == 0 {
		return
	}
	ownerEpoch := mgr.SessionEpoch(sid)
	delEpoch := mgr.SessionDeleteEpoch(sid)
	refs := make([]ai.PendingReconfirmRef, 0, len(items))
	for _, it := range items {
		qid := strings.TrimSpace(it.ID)
		refs = append(refs, ai.PendingReconfirmRef{
			EntryID: qid,
			OriginKey: ai.ReconfirmOriginKey{
				SessionID:       sid,
				SessionEpoch:    ownerEpoch,
				HasSessionEpoch: ownerEpoch != 0,
				DeleteEpoch:     delEpoch,
				HasDeleteEpoch:  true,
				QueueID:         qid,
				NoSpanItem:      true,
			},
			Prompt: it,
		})
	}
	_, _ = mgr.AddPendingReconfirmEntriesWithOrigin(sid, refs...)
}

func composerDraftMatchesSessionKey(draftKey, curKey ComposerSessionKey) bool {
	if strings.TrimSpace(draftKey.SessionID) != "" && strings.TrimSpace(curKey.SessionID) != "" &&
		strings.TrimSpace(draftKey.SessionID) != strings.TrimSpace(curKey.SessionID) {
		return false
	}
	if draftKey.ManagerSeq != 0 && curKey.ManagerSeq != 0 && draftKey.ManagerSeq != curKey.ManagerSeq {
		return false
	}
	if draftKey.ManagerInstance != 0 && curKey.ManagerInstance != 0 && draftKey.ManagerInstance != curKey.ManagerInstance {
		return false
	}
	if draftKey.DeleteEpoch != curKey.DeleteEpoch {
		return false
	}
	if !isEmptyWorkspacePath(draftKey.WorkspaceRoot) && !isEmptyWorkspacePath(curKey.WorkspaceRoot) &&
		!sameRawWorkspaceDir(draftKey.WorkspaceRoot, curKey.WorkspaceRoot) {
		return false
	}
	return true
}

func (a *App) currentComposerSessionKey(sessionID string) ComposerSessionKey {
	sid := strings.TrimSpace(sessionID)
	if a == nil || sid == "" {
		return ComposerSessionKey{SessionID: sid}
	}
	mgr := a.ai.mgr
	if mgr == nil {
		mgr = a.ai.mgrAtomic.Load()
	}
	key := ComposerSessionKey{
		SessionID:  sid,
		ManagerSeq: a.ai.mgrSeq.Load(),
	}
	if mgr != nil {
		key.ManagerInstance = mgr.InstanceSeq()
		key.SessionEpoch = mgr.SessionEpoch(sid)
		key.DeleteEpoch = mgr.SessionDeleteEpoch(sid)
		if snap, ok := mgr.SessionSnapshot(sid); ok {
			key.WorkspaceRoot = rawWorkspacePath(snap.WorkspaceRoot)
		}
	}
	return key
}

// migrateComposerOwnerEpochForSession updates ONLY the live OwnerSessionEpoch
// view on both the active ComposerDocument (if sessionID is currently open)
// and any inactive draft in a.ai.drafts[sessionID] after a legitimate
// continuous remount (RemountSessionIfContinuous). Every span's immutable
// Origin/OriginKey is NEVER rewritten.
func (a *App) migrateComposerOwnerEpochForSession(mgr *ai.Manager, sessionID string, expectedOldEpoch, newOwnerEpoch uint64) {
	if a == nil || mgr == nil || newOwnerEpoch == 0 {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	mgrInst := mgr.InstanceSeq()
	curDelEpoch := mgr.SessionDeleteEpoch(sid)
	var curWS string
	if snap, ok := mgr.SessionSnapshot(sid); ok {
		curWS = rawWorkspacePath(snap.WorkspaceRoot)
	}
	canMigrate := func(doc *ComposerDocument) bool {
		if doc == nil || strings.TrimSpace(doc.SessionKey.SessionID) != sid {
			return false
		}
		if doc.SessionKey.ManagerInstance != 0 && mgrInst != 0 && doc.SessionKey.ManagerInstance != mgrInst {
			return false
		}
		if doc.SessionKey.DeleteEpoch != curDelEpoch {
			return false
		}
		if !isEmptyWorkspacePath(doc.SessionKey.WorkspaceRoot) && !isEmptyWorkspacePath(curWS) &&
			!sameRawWorkspaceDir(doc.SessionKey.WorkspaceRoot, curWS) {
			return false
		}
		if expectedOldEpoch != 0 && doc.SessionKey.SessionEpoch != 0 && doc.SessionKey.SessionEpoch != expectedOldEpoch {
			return false
		}
		return true
	}
	if a.ai.composerDoc != nil && strings.TrimSpace(a.ai.activeID) == sid && canMigrate(a.ai.composerDoc) {
		a.ai.composerDoc.SessionKey.SessionEpoch = newOwnerEpoch
		if mgrInst != 0 {
			a.ai.composerDoc.SessionKey.ManagerInstance = mgrInst
		}
		if curWS != "" {
			a.ai.composerDoc.SessionKey.WorkspaceRoot = curWS
		}
	}
	if a.ai.drafts != nil {
		if draft, ok := a.ai.drafts[sid]; ok && canMigrate(draft.doc) {
			draft.doc.SessionKey.SessionEpoch = newOwnerEpoch
			if mgrInst != 0 {
				draft.doc.SessionKey.ManagerInstance = mgrInst
			}
			if curWS != "" {
				draft.doc.SessionKey.WorkspaceRoot = curWS
			}
			a.ai.drafts[sid] = draft
		}
	}
}

func (a *App) ensureActiveComposerDoc(sessionID string) *ComposerDocument {
	if a == nil {
		return nil
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = strings.TrimSpace(a.ai.activeID)
	}
	curKey := a.currentComposerSessionKey(sid)
	if a.ai.composerDoc == nil {
		doc := NewComposerDocument(curKey)
		doc.Text = a.ai.input
		if len(a.ai.attachments) > 0 {
			doc.SyncAttachmentsFromSlice(a.ai.attachments)
		}
		a.ai.composerDoc = doc
		return doc
	}
	if a.ai.composerDoc.SessionKey.SessionID == "" && sid != "" {
		a.ai.composerDoc.SessionKey = curKey
		return a.ai.composerDoc
	}
	if sid != "" && (a.ai.composerDoc.SessionKey.SessionID != sid || !composerDraftMatchesSessionKey(a.ai.composerDoc.SessionKey, curKey)) {
		// Session switched without selectAIConversation or logical session was deleted/recreated.
		doc := NewComposerDocument(curKey)
		if a.ai.composerDoc.SessionKey.SessionID != sid {
			doc.Text = a.ai.input
			if len(a.ai.attachments) > 0 {
				doc.SyncAttachmentsFromSlice(a.ai.attachments)
			}
		} else {
			a.ai.input = ""
			a.ai.lastObservedInput = ""
			a.ai.attachments = nil
		}
		a.ai.composerDoc = doc
	}
	return a.ai.composerDoc
}

func (a *App) syncFieldsFromComposerDoc(doc *ComposerDocument) {
	if a == nil || doc == nil {
		return
	}
	a.ai.input = doc.Text
	a.ai.lastObservedInput = doc.Text
	a.ai.attachments = doc.LiveAttachments()
}

func (a *App) syncComposerDocFromFields(sessionID string, sel *composerSelectionTransition) *ComposerDocument {
	if a == nil {
		return nil
	}
	doc := a.ensureActiveComposerDoc(sessionID)
	if doc == nil {
		return nil
	}
	doc.SyncAttachmentsFromSlice(a.ai.attachments)
	if a.ai.input != doc.Text {
		doc.SyncFromText(a.ai.input, sel)
	}
	a.ai.lastObservedInput = doc.Text
	return doc
}

func (a *App) snapshotActiveComposerDoc() *ComposerDocument {
	if a == nil {
		return nil
	}
	return a.syncComposerDocFromFields(a.ai.activeID, nil).Clone()
}

func (a *App) restoreActiveComposerDocSnapshot(snap *ComposerDocument) {
	if a == nil {
		return
	}
	if snap == nil {
		a.ai.composerDoc = NewComposerDocument(a.currentComposerSessionKey(a.ai.activeID))
		a.syncFieldsFromComposerDoc(a.ai.composerDoc)
		return
	}
	cp := snap.Clone()
	a.ai.composerDoc = cp
	a.syncFieldsFromComposerDoc(cp)
}

func (a *App) setComposerTextProgrammatic(text string, reason ComposerEditReason) {
	if a == nil {
		return
	}
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc == nil {
		a.ai.input = text
		a.ai.lastObservedInput = text
		return
	}
	doc.ApplyEdit(0, len(doc.Text), text, reason)
	a.syncFieldsFromComposerDoc(doc)
}

func (a *App) clearComposerTextProgrammatic(reason ComposerEditReason) {
	a.setComposerTextProgrammatic("", reason)
}

func (a *App) appendComposerTextProgrammatic(text, sep string, reason ComposerEditReason) {
	if a == nil || strings.TrimSpace(text) == "" {
		return
	}
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc == nil {
		if strings.TrimSpace(a.ai.input) == "" {
			a.ai.input = text
		} else {
			a.ai.input = a.ai.input + sep + text
		}
		a.ai.lastObservedInput = a.ai.input
		return
	}
	if strings.TrimSpace(doc.Text) == "" {
		doc.ApplyEdit(0, len(doc.Text), text, reason)
	} else {
		doc.ApplyEdit(len(doc.Text), len(doc.Text), sep+text, reason)
	}
	a.syncFieldsFromComposerDoc(doc)
}

func (a *App) appendComposerTextRaw(text string, reason ComposerEditReason) {
	if a == nil || text == "" {
		return
	}
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc == nil {
		a.ai.input += text
		a.ai.lastObservedInput = a.ai.input
		return
	}
	doc.ApplyEdit(len(doc.Text), len(doc.Text), text, reason)
	a.syncFieldsFromComposerDoc(doc)
}

func (a *App) prependComposerTextProgrammatic(prefix string, reason ComposerEditReason) {
	if a == nil || prefix == "" {
		return
	}
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc == nil {
		a.ai.input = prefix + a.ai.input
		a.ai.lastObservedInput = a.ai.input
		return
	}
	doc.ApplyEdit(0, 0, prefix, reason)
	a.syncFieldsFromComposerDoc(doc)
}

func (a *App) stripTrailingAtTokenFromComposer() {
	if a == nil {
		return
	}
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc == nil {
		a.ai.input = stripTrailingAtToken(a.ai.input)
		a.ai.lastObservedInput = a.ai.input
		return
	}
	stripped := stripTrailingAtToken(doc.Text)
	if stripped == doc.Text {
		return
	}
	if strings.HasPrefix(doc.Text, stripped) {
		doc.ApplyEdit(len(stripped), len(doc.Text), "", ComposerEditProgram)
	} else {
		doc.ApplyEdit(0, len(doc.Text), stripped, ComposerEditProgram)
	}
	a.syncFieldsFromComposerDoc(doc)
}

func (a *App) clearActiveComposerDoc(sessionID string, reason ComposerEditReason) uint64 {
	if a == nil {
		return 0
	}
	doc := a.ensureActiveComposerDoc(sessionID)
	if doc == nil {
		a.ai.input = ""
		a.ai.lastObservedInput = ""
		a.ai.attachments = nil
		return 0
	}
	doc.SessionKey = a.currentComposerSessionKey(sessionID)
	doc.clearAll(reason)
	a.syncFieldsFromComposerDoc(doc)
	return doc.Revision
}

func (a *App) replaceComposerAttachmentsProgrammatic(atts []ai.ContextAttachment) {
	if a == nil {
		return
	}
	doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
	if doc == nil {
		a.ai.attachments = slices.Clone(atts)
		return
	}
	doc.pushUndo(ComposerEditProgram, len(doc.Text), len(doc.Text), len(doc.Text), "", "")
	doc.Attachments = nil
	for _, att := range atts {
		doc.NextAttID++
		doc.Attachments = append(doc.Attachments, ComposerAttachment{
			InstanceID:  doc.NextAttID,
			DisplayName: att.Label,
			Current:     att,
			UserOwned:   true,
		})
	}
	doc.Revision++
	a.syncFieldsFromComposerDoc(doc)
}

func (a *App) removeComposerAttachmentAt(sessionID string, idx int) {
	if a == nil {
		return
	}
	doc := a.syncComposerDocFromFields(sessionID, nil)
	if doc == nil {
		if idx >= 0 && idx < len(a.ai.attachments) {
			a.ai.attachments = slices.Delete(a.ai.attachments, idx, idx+1)
		}
		return
	}
	if _, ok := doc.RemoveAttachmentAt(idx); ok {
		a.syncFieldsFromComposerDoc(doc)
	}
}

func (a *App) reconfirmKeyForEntry(mgr *ai.Manager, sessionID string, entry ai.QueuedPrompt) ReconfirmKey {
	sid := strings.TrimSpace(sessionID)
	key := ReconfirmKey{
		SessionID: sid,
		QueueID:   strings.TrimSpace(entry.ID),
	}
	if mgr == nil && a != nil {
		mgr = a.ai.mgr
		if mgr == nil {
			mgr = a.ai.mgrAtomic.Load()
		}
	}
	if mgr != nil && sid != "" {
		ep := mgr.SessionEpoch(sid)
		key.SessionEpoch = ep
		key.HasSessionEpoch = ep != 0
		key.DeleteEpoch = mgr.SessionDeleteEpoch(sid)
		key.HasDeleteEpoch = true
	}
	return key
}

func (a *App) reconfirmOriginKeyForEntry(mgr *ai.Manager, sessionID string, entry ai.QueuedPrompt) ReconfirmKey {
	sid := strings.TrimSpace(sessionID)
	if mgr == nil && a != nil {
		mgr = a.ai.mgr
		if mgr == nil {
			mgr = a.ai.mgrAtomic.Load()
		}
	}
	if mgr != nil && sid != "" {
		liveRefs, _, _ := mgr.PendingReconfirmRefs(sid)
		if ref, ok := findPendingReconfirmRef(liveRefs, strings.TrimSpace(entry.ID), entry, -1); ok {
			return ref.OriginKey
		}
	}
	return a.reconfirmKeyForEntry(mgr, sid, entry)
}

func findPendingReconfirmRef(refs []ai.PendingReconfirmRef, queueID string, fallbackEntry ai.QueuedPrompt, fallbackIdx int) (ai.PendingReconfirmRef, bool) {
	qid := strings.TrimSpace(queueID)
	if qid != "" {
		for _, ref := range refs {
			if strings.TrimSpace(ref.EntryID) == qid ||
				strings.TrimSpace(ref.OriginKey.QueueID) == qid ||
				strings.TrimSpace(ref.Prompt.ID) == qid {
				return ref.Clone(), true
			}
		}
		return ai.PendingReconfirmRef{}, false
	}
	// Legacy ID-less entry: require exact match at fallbackIdx or a unique
	// ID-less exact match so list reordering cannot remove the wrong entry.
	if fallbackIdx >= 0 && fallbackIdx < len(refs) {
		r := refs[fallbackIdx]
		if strings.TrimSpace(r.Prompt.ID) == "" && r.Prompt.Text == fallbackEntry.Text && queuedAttachmentsEqual(r.Prompt.Attachments, fallbackEntry.Attachments) {
			return r.Clone(), true
		}
	}
	matchIdx := -1
	for i, r := range refs {
		if strings.TrimSpace(r.Prompt.ID) == "" && r.Prompt.Text == fallbackEntry.Text && queuedAttachmentsEqual(r.Prompt.Attachments, fallbackEntry.Attachments) {
			if matchIdx >= 0 {
				return ai.PendingReconfirmRef{}, false
			}
			matchIdx = i
		}
	}
	if matchIdx >= 0 {
		return refs[matchIdx].Clone(), true
	}
	return ai.PendingReconfirmRef{}, false
}

func alignPendingReconfirmRefs(liveRefs []ai.PendingReconfirmRef, entries []ai.QueuedPrompt) []ai.PendingReconfirmRef {
	if len(entries) == 0 || len(liveRefs) == 0 {
		return nil
	}
	if len(liveRefs) == len(entries) {
		same := true
		for i := range entries {
			if strings.TrimSpace(liveRefs[i].Prompt.ID) != strings.TrimSpace(entries[i].ID) ||
				liveRefs[i].Prompt.Text != entries[i].Text ||
				!queuedAttachmentsEqual(liveRefs[i].Prompt.Attachments, entries[i].Attachments) {
				same = false
				break
			}
		}
		if same {
			out := make([]ai.PendingReconfirmRef, len(liveRefs))
			for i := range liveRefs {
				out[i] = liveRefs[i].Clone()
			}
			return out
		}
	}
	used := make([]bool, len(liveRefs))
	out := make([]ai.PendingReconfirmRef, 0, len(entries))
	for _, entry := range entries {
		qid := strings.TrimSpace(entry.ID)
		matched := -1
		if qid != "" {
			for i, r := range liveRefs {
				if used[i] {
					continue
				}
				if strings.TrimSpace(r.EntryID) == qid || strings.TrimSpace(r.OriginKey.QueueID) == qid || strings.TrimSpace(r.Prompt.ID) == qid {
					matched = i
					break
				}
			}
		} else {
			for i, r := range liveRefs {
				if used[i] {
					continue
				}
				if strings.TrimSpace(r.Prompt.ID) == "" && r.Prompt.Text == entry.Text && queuedAttachmentsEqual(r.Prompt.Attachments, entry.Attachments) {
					matched = i
					break
				}
			}
		}
		if matched >= 0 {
			used[matched] = true
			out = append(out, liveRefs[matched].Clone())
		}
	}
	return out
}

// prepareComposerDocForReconfirmAction applies action for (originKey, entry)
// strictly on a cloned ComposerDocument BEFORE Manager mutation. It enforces
// fail-closed provenance checks so a mismatched OriginKey can NEVER remove a
// Manager entry while leaving an ambiguous span blocked, resolves visible
// ambiguous spans in place without duplicating prompt text, and verifies full
// attachment merge before succeeding.
func prepareComposerDocForReconfirmAction(doc *ComposerDocument, originKey ReconfirmKey, entry ai.QueuedPrompt, action ReconfirmAction) bool {
	if doc == nil {
		return false
	}
	originKey.SessionID = strings.TrimSpace(originKey.SessionID)
	originKey.QueueID = strings.TrimSpace(originKey.QueueID)

	matched := doc.matchingDriftedAmbiguousSpans(originKey, entry.Text)
	if len(matched) == 0 {
		// Fail closed if doc has an unresolved DriftedAmbiguous span sharing
		// the same QueueID or SegmentID that rejected originKey (e.g. wrong
		// SessionEpoch or DeleteEpoch).
		for _, s := range doc.Spans {
			if !s.DriftedAmbiguous {
				continue
			}
			if originKey.QueueID != "" && strings.TrimSpace(s.QueueID) == originKey.QueueID {
				return false
			}
			if originKey.HasSegmentID && originKey.SegmentID != 0 && s.SegmentID == originKey.SegmentID {
				return false
			}
		}
		// If originKey originated from a composer span (not a plain non-span
		// item), verify either that exact span was already explicitly edited
		// or deleted by the user, OR the document has no unresolved ambiguity.
		if originKey.HasSegmentID && originKey.SegmentID != 0 && !originKey.NoSpanItem {
			hasUserEditedTombstone := false
			for _, s := range doc.Spans {
				if !s.DriftedAmbiguous && reconfirmKeyMatchesSpan(originKey, s) {
					hasUserEditedTombstone = true
					break
				}
			}
			if !hasUserEditedTombstone && doc.HasDriftedAmbiguity() {
				return false
			}
		}
	}

	switch action {
	case ReconfirmActionDiscard:
		if len(matched) > 0 {
			if !doc.ResolveAmbiguityByKey(originKey, entry.Text) {
				return false
			}
		} else if !originKey.NoSpanItem && (originKey.QueueID != "" || (originKey.HasSegmentID && originKey.SegmentID != 0)) {
			// Span was already edited/deleted by user; record durable key so Undo cannot resurrect ambiguity.
			for _, s := range doc.Spans {
				if reconfirmKeyMatchesSpan(originKey, s) {
					doc.markReconfirmKeyResolved(originKey)
					doc.markReconfirmKeyResolved(s.reconfirmKey())
					break
				}
			}
		}
		return true

	case ReconfirmActionFillText, ReconfirmActionFillWithAttach:
		includeAttachments := action == ReconfirmActionFillWithAttach
		if includeAttachments && len(entry.Attachments) > 0 {
			simNextID := doc.NextAttID
			merged, ok := mergeComposerAttachmentsForOwner(doc.Attachments, &simNextID, entry.Attachments, true, 0, "")
			if !ok {
				return false
			}
			for _, att := range entry.Attachments {
				present := false
				for _, slot := range merged {
					if contextAttachmentSamePayload(slot.Current, att) {
						present = true
						break
					}
				}
				if !present {
					return false
				}
			}
			doc.pushUndo(ComposerEditConfirm, len(doc.Text), len(doc.Text), len(doc.Text), "", "")
			doc.Attachments = merged
			doc.NextAttID = simNextID
			doc.Revision++
		}
		entryText := strings.TrimSpace(entry.Text)
		if entryText != "" {
			// If the matched ambiguous span's exact text is ALREADY visible in
			// doc.Text, resolve the ambiguity in place without duplicating it.
			alreadyVisibleInSpan := false
			for _, idx := range matched {
				s := doc.Spans[idx]
				if s.Start >= 0 && s.End <= len(doc.Text) && s.End >= s.Start &&
					doc.Text[s.Start:s.End] == s.OriginalText &&
					(s.OriginalText == entry.Text || strings.TrimSpace(s.OriginalText) == entryText) {
					alreadyVisibleInSpan = true
					break
				}
			}
			if !alreadyVisibleInSpan {
				if strings.TrimSpace(doc.Text) == "" {
					doc.ApplyEdit(0, len(doc.Text), entryText, ComposerEditConfirm)
				} else {
					doc.ApplyEdit(len(doc.Text), len(doc.Text), "\n\n"+entryText, ComposerEditConfirm)
				}
			}
		}
		if len(matched) > 0 {
			if !doc.ResolveAmbiguityByKey(originKey, entry.Text) {
				return false
			}
		} else if !originKey.NoSpanItem && (originKey.QueueID != "" || (originKey.HasSegmentID && originKey.SegmentID != 0)) {
			for _, s := range doc.Spans {
				if reconfirmKeyMatchesSpan(originKey, s) {
					doc.markReconfirmKeyResolved(originKey)
					doc.markReconfirmKeyResolved(s.reconfirmKey())
					break
				}
			}
		}
		if entryText != "" && !strings.Contains(doc.Text, entryText) {
			return false
		}
		if includeAttachments && len(entry.Attachments) > 0 {
			for _, att := range entry.Attachments {
				present := false
				for _, slot := range doc.Attachments {
					if contextAttachmentSamePayload(slot.Current, att) {
						present = true
						break
					}
				}
				if !present {
					return false
				}
			}
		}
		return true

	default:
		return false
	}
}

func (a *App) confirmReconfirmIntoComposer(sessionID string, entry ai.QueuedPrompt, includeAttachments bool) bool {
	return a.confirmReconfirmIntoComposerByKey(sessionID, a.reconfirmOriginKeyForEntry(nil, sessionID, entry), entry, includeAttachments)
}

func (a *App) confirmReconfirmIntoComposerByKey(sessionID string, key ReconfirmKey, entry ai.QueuedPrompt, includeAttachments bool) bool {
	if a == nil {
		return false
	}
	doc := a.syncComposerDocFromFields(sessionID, nil)
	if doc == nil {
		return false
	}
	action := ReconfirmActionFillText
	if includeAttachments {
		action = ReconfirmActionFillWithAttach
	}
	prepared := doc.Clone()
	if !prepareComposerDocForReconfirmAction(prepared, key, entry, action) {
		return false
	}
	a.ai.composerDoc = prepared
	a.syncFieldsFromComposerDoc(prepared)
	return true
}

func (a *App) discardPendingReconfirmInComposer(sessionID string, entry ai.QueuedPrompt) {
	a.discardPendingReconfirmInComposerByKey(sessionID, a.reconfirmOriginKeyForEntry(nil, sessionID, entry), entry)
}

func (a *App) discardPendingReconfirmInComposerByKey(sessionID string, key ReconfirmKey, entry ai.QueuedPrompt) {
	if a == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid != "" && strings.TrimSpace(a.ai.activeID) != sid {
		if draft, ok := a.ai.drafts[sid]; ok && draft.doc != nil {
			prepared := draft.doc.Clone()
			if prepareComposerDocForReconfirmAction(prepared, key, entry, ReconfirmActionDiscard) {
				draft.doc = prepared
				draft.text = prepared.Text
				draft.attachments = prepared.LiveAttachments()
				a.ai.drafts[sid] = draft
			}
		}
		return
	}
	doc := a.syncComposerDocFromFields(sessionID, nil)
	if doc == nil {
		return
	}
	prepared := doc.Clone()
	if !prepareComposerDocForReconfirmAction(prepared, key, entry, ReconfirmActionDiscard) {
		return
	}
	a.ai.composerDoc = prepared
	a.syncFieldsFromComposerDoc(prepared)
}

// ResolvePendingRef atomically validates ref's OwnerSessionEpoch, ListRevision,
// EntryVersion, DeleteEpoch, and immutable OriginKey against mgr, prepares a
// cloned ComposerDocument (targeting either the active composer OR an inactive
// session draft in a.ai.drafts[sessionID]) BEFORE mutating Manager, commits
// removal via mgr.CompareAndRemovePendingReconfirmNoNotify, installs the
// prepared document ONLY on CAS success, and then calls mgr.NotifyChanged().
func (a *App) ResolvePendingRef(
	mgr *ai.Manager,
	sessionID, repoRoot string,
	ref ai.PendingReconfirmRef,
	action ReconfirmAction,
) (ai.QueuedPrompt, bool) {
	if a == nil || a.winClosed.Load() {
		return ai.QueuedPrompt{}, false
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ai.QueuedPrompt{}, false
	}
	if mgr == nil {
		mgr = a.ai.mgr
		if mgr == nil {
			mgr = a.ai.mgrAtomic.Load()
		}
	}
	if mgr == nil || mgr.IsClosed() {
		return ai.QueuedPrompt{}, false
	}
	activeMgr := a.ai.mgr
	if activeMgr == nil {
		activeMgr = a.ai.mgrAtomic.Load()
	}
	if activeMgr != nil && activeMgr != mgr {
		return ai.QueuedPrompt{}, false
	}
	if ref.EntryID == "" || ref.EntryVersion == 0 || ref.OwnerSessionEpoch == 0 {
		return ai.QueuedPrompt{}, false
	}
	if ref.OriginKey.SessionID != "" && strings.TrimSpace(ref.OriginKey.SessionID) != sid {
		return ai.QueuedPrompt{}, false
	}

	// Step 1: Pre-validate freshness (OwnerSessionEpoch, ListRevision,
	// DeleteEpoch, and exact live EntryID+EntryVersion+OriginKey).
	liveRefs, curOwnerEpoch, curListRev := mgr.PendingReconfirmRefs(sid)
	curDelEpoch := mgr.SessionDeleteEpoch(sid)
	if curOwnerEpoch == 0 || ref.OwnerSessionEpoch != curOwnerEpoch {
		return ai.QueuedPrompt{}, false
	}
	if ref.ListRevision != 0 && curListRev != ref.ListRevision {
		return ai.QueuedPrompt{}, false
	}
	if ref.OriginKey.HasDeleteEpoch && ref.OriginKey.DeleteEpoch != curDelEpoch {
		return ai.QueuedPrompt{}, false
	}
	var liveRef ai.PendingReconfirmRef
	foundLive := false
	for _, cand := range liveRefs {
		if cand.EntryID == ref.EntryID && cand.EntryVersion == ref.EntryVersion && cand.OriginKey == ref.OriginKey {
			liveRef = cand.Clone()
			foundLive = true
			break
		}
	}
	if !foundLive {
		return ai.QueuedPrompt{}, false
	}
	// Preserve caller's captured ListRevision when non-zero for strict CAS.
	if ref.ListRevision != 0 {
		liveRef.ListRevision = ref.ListRevision
	}

	// Step 2: Clone target ComposerDocument (active composer OR inactive draft
	// in a.ai.drafts[sid]) and prepare BEFORE mutating Manager or switching UI.
	curKey := a.currentComposerSessionKey(sid)
	isActive := strings.TrimSpace(a.ai.activeID) == sid
	hadOrphanDraft := false
	var (
		baseDoc *ComposerDocument
		baseRev uint64
	)
	if isActive {
		curDoc := a.syncComposerDocFromFields(sid, nil)
		if curDoc != nil {
			if curDoc.SessionKey.SessionID == sid && !composerDraftMatchesSessionKey(curDoc.SessionKey, curKey) {
				return ai.QueuedPrompt{}, false
			}
			baseRev = curDoc.Revision
			baseDoc = curDoc.Clone()
		} else {
			baseDoc = NewComposerDocument(curKey)
		}
	} else {
		draft, hasDraft := a.ai.drafts[sid]
		if hasDraft && draft.doc != nil {
			if !composerDraftMatchesSessionKey(draft.doc.SessionKey, curKey) {
				return ai.QueuedPrompt{}, false
			}
			baseRev = draft.doc.Revision
			baseDoc = draft.doc.Clone()
		} else {
			baseDoc = NewComposerDocument(curKey)
			if hasDraft {
				if draft.text != "" {
					baseDoc.Text = draft.text
				}
				if len(draft.attachments) > 0 {
					baseDoc.SyncAttachmentsFromSlice(draft.attachments)
				}
			} else if strings.TrimSpace(a.ai.activeID) == "" && (action == ReconfirmActionFillText || action == ReconfirmActionFillWithAttach) {
				if strings.TrimSpace(a.ai.input) != "" {
					baseDoc.Text = a.ai.input
					hadOrphanDraft = true
				}
				if len(a.ai.attachments) > 0 {
					baseDoc.SyncAttachmentsFromSlice(a.ai.attachments)
					hadOrphanDraft = true
				}
			}
		}
	}

	if !prepareComposerDocForReconfirmAction(baseDoc, liveRef.OriginKey, liveRef.Prompt, action) {
		return ai.QueuedPrompt{}, false
	}

	// Verify UI document did not mutate underneath us before CAS commit.
	if isActive {
		if strings.TrimSpace(a.ai.activeID) != sid {
			return ai.QueuedPrompt{}, false
		}
		if a.ai.composerDoc != nil && a.ai.composerDoc.Revision != baseRev {
			return ai.QueuedPrompt{}, false
		}
	} else if draft, ok := a.ai.drafts[sid]; ok && draft.doc != nil && draft.doc.Revision != baseRev {
		return ai.QueuedPrompt{}, false
	}

	// Step 3: Atomic CAS commit on Manager (zero mutation on any mismatch).
	removedRef, ok := mgr.CompareAndRemovePendingReconfirmNoNotify(sid, liveRef)
	if !ok {
		return ai.QueuedPrompt{}, false
	}

	// Step 4: Install prepared document atomically, then notify Manager.
	baseDoc.SessionKey = a.currentComposerSessionKey(sid)
	if isActive {
		a.ai.composerDoc = baseDoc
		a.syncFieldsFromComposerDoc(baseDoc)
		if repoRoot != "" && (action == ReconfirmActionFillText || action == ReconfirmActionFillWithAttach) {
			a.ai.show = true
			a.ai.focusComposerEnd = true
		}
	} else {
		if a.ai.drafts == nil {
			a.ai.drafts = make(map[string]chatDraft)
		}
		a.ai.drafts[sid] = chatDraft{
			text:        baseDoc.Text,
			attachments: baseDoc.LiveAttachments(),
			doc:         baseDoc,
		}
		if hadOrphanDraft && strings.TrimSpace(a.ai.activeID) == "" {
			a.ai.input = ""
			a.ai.lastObservedInput = ""
			a.ai.attachments = nil
		}
	}
	mgr.NotifyChanged()

	// For review-tab "Restore to Input" on an inactive session, switch AFTER
	// CAS commit and installation so previously active session B's draft is
	// cleanly preserved in a.ai.drafts[B] and sid loads the already-resolved doc.
	if !isActive && repoRoot != "" && (action == ReconfirmActionFillText || action == ReconfirmActionFillWithAttach) {
		_ = mgr.GetRuntime(repoRoot, sid)
		a.selectAIConversation(sid)
		a.ai.show = true
		a.ai.focusComposerEnd = true
	}
	return removedRef.Prompt, true
}

// ResolvePendingByID verifies owner-epoch freshness on key, locates the live
// PendingReconfirmRef strictly by QueueID (never stale index), and delegates
// to ResolvePendingRef for atomic prepare-before-commit CAS resolution.
func (a *App) ResolvePendingByID(
	mgr *ai.Manager,
	sessionID, repoRoot string,
	key ReconfirmKey,
	fallbackEntry ai.QueuedPrompt,
	fallbackIdx int,
	action ReconfirmAction,
) (ai.QueuedPrompt, bool) {
	if a == nil || a.winClosed.Load() {
		return ai.QueuedPrompt{}, false
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ai.QueuedPrompt{}, false
	}
	if mgr == nil {
		mgr = a.ai.mgr
		if mgr == nil {
			mgr = a.ai.mgrAtomic.Load()
		}
	}
	if mgr == nil || mgr.IsClosed() {
		return ai.QueuedPrompt{}, false
	}

	liveRefs, curOwnerEpoch, _ := mgr.PendingReconfirmRefs(sid)
	curDelEpoch := mgr.SessionDeleteEpoch(sid)
	// Reject stale clicks passing an older owner SessionEpoch (e.g. pre-refresh
	// epoch 2 after continuous refresh bumped OwnerSessionEpoch to 3) or stale DeleteEpoch.
	if curOwnerEpoch != 0 && (key.HasSessionEpoch || key.SessionEpoch != 0) && key.SessionEpoch != curOwnerEpoch {
		return ai.QueuedPrompt{}, false
	}
	if key.HasDeleteEpoch && key.DeleteEpoch != curDelEpoch {
		return ai.QueuedPrompt{}, false
	}
	qid := strings.TrimSpace(key.QueueID)
	if qid == "" {
		qid = strings.TrimSpace(fallbackEntry.ID)
	}
	matchedRef, found := findPendingReconfirmRef(liveRefs, qid, fallbackEntry, fallbackIdx)
	if !found {
		return ai.QueuedPrompt{}, false
	}
	return a.ResolvePendingRef(mgr, sid, repoRoot, matchedRef, action)
}

// syncRecoveredComposerOffsets synchronizes the active ComposerDocument with
// any direct changes in a.ai.input or a.ai.attachments.
func (a *App) syncRecoveredComposerOffsets(sessionID string) {
	if a == nil {
		return
	}
	a.syncComposerDocFromFields(sessionID, nil)
}

// restoreRecoveredComposerItems restores one or more queued prompts carrying
// individual per-item provenance into the live ComposerDocument.
func (a *App) restoreRecoveredComposerItems(sessionID string, items []RecoveredComposerItem) bool {
	if a == nil || len(items) == 0 {
		return true
	}
	sid := strings.TrimSpace(sessionID)
	doc := a.syncComposerDocFromFields(sid, nil)
	if doc == nil {
		return false
	}
	if !doc.RestoreRecoveredItems(sid, items) {
		return false
	}
	a.syncFieldsFromComposerDoc(doc)
	return true
}

// restoreQueuedPromptsToComposerTracked restores one or more queued prompts
// into the live composer while preserving each item's independent provenance,
// exact UTF-8 byte offset span, auto-inserted separators, and per-item
// attachment ownership inside ComposerDocument.
func (a *App) restoreQueuedPromptsToComposerTracked(sessionID, targetID, runID string, origin unsentPromptOrigin, items []ai.QueuedPrompt) bool {
	if a == nil || len(items) == 0 {
		return true
	}
	recs := make([]RecoveredComposerItem, 0, len(items))
	for _, it := range items {
		recs = append(recs, RecoveredComposerItem{
			Item:     it,
			Origin:   origin,
			TargetID: targetID,
			RunID:    runID,
		})
	}
	return a.restoreRecoveredComposerItems(sessionID, recs)
}

func (a *App) isRecoveredComposerSpanOriginValid(mgr *ai.Manager, span ComposerSpan) bool {
	if a == nil || mgr == nil || a.winClosed.Load() || mgr.IsClosed() {
		return false
	}
	activeMgr := a.ai.mgr
	if activeMgr == nil {
		activeMgr = a.ai.mgrAtomic.Load()
	}
	if activeMgr != mgr {
		return false
	}
	sid := strings.TrimSpace(span.SessionID)
	if sid == "" {
		return false
	}
	snap, ok := mgr.SessionSnapshot(sid)
	if !ok {
		return false
	}
	policy, hasPolicy := mgr.LatestEffectivePolicy(sid)
	ctxBad, idBad := a.validateRecoveredOriginAgainstSession(mgr, sid, snap, policy, hasPolicy, span.TargetID, span.RunID, span.Origin)
	return !ctxBad && !idBad
}

// reconcileRecoveredComposerForSession checks every recovered span and
// attachment inside the active ComposerDocument for sessionID against the
// session's latest local and cross-window backend/model/ContextEpoch/policy/
// target state.
//   - Intact drifted spans are stripped cleanly (removing only their own
//     auto-inserted separator) and quarantined with ONLY still-present text and
//     still-present attachments.
//   - Deleted/edited text with still-present attachments quarantines Text=""
//     and ONLY the still-present attachments (never resurrecting deleted text).
//   - Ambiguous drifted spans preserve visible composer text, quarantine for
//     per-item confirmation, and block silent submission until resolved.
//   - Tombstoned spans and Undo history are preserved so subsequent Undo back
//     to old text still restores provenance and triggers reconciliation.
func (a *App) reconcileRecoveredComposerForSession(sessionID string) {
	if a == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	mgr := a.ai.mgr
	if mgr == nil {
		mgr = a.ai.mgrAtomic.Load()
	}
	if mgr == nil {
		return
	}
	isActive := strings.TrimSpace(a.ai.activeID) == sid
	curKey := a.currentComposerSessionKey(sid)

	var doc *ComposerDocument
	if isActive {
		if a.ai.composerDoc == nil {
			return
		}
		if a.ai.composerDoc.SessionKey.SessionID == sid && !composerDraftMatchesSessionKey(a.ai.composerDoc.SessionKey, curKey) {
			// Logical session was deleted+recreated or belongs to another manager/workspace:
			// never migrate or quarantine old spans onto the recreated session.
			fresh := NewComposerDocument(curKey)
			a.ai.composerDoc = fresh
			a.syncFieldsFromComposerDoc(fresh)
			return
		}
		if len(a.ai.composerDoc.Spans) == 0 && len(a.ai.composerDoc.Undo) == 0 && len(a.ai.composerDoc.Redo) == 0 {
			if a.ai.composerDoc.SessionKey.SessionID == sid {
				a.ai.composerDoc.SessionKey = curKey
			}
			return
		}
		doc = a.syncComposerDocFromFields(sid, nil)
	} else {
		draft, ok := a.ai.drafts[sid]
		if !ok || draft.doc == nil {
			return
		}
		if !composerDraftMatchesSessionKey(draft.doc.SessionKey, curKey) {
			delete(a.ai.drafts, sid)
			return
		}
		if len(draft.doc.Spans) == 0 && len(draft.doc.Undo) == 0 && len(draft.doc.Redo) == 0 {
			draft.doc.SessionKey = curKey
			a.ai.drafts[sid] = draft
			return
		}
		doc = draft.doc
	}
	if doc == nil || len(doc.Spans) == 0 {
		if doc != nil && doc.SessionKey.SessionID == sid {
			doc.SessionKey = curKey
		}
		return
	}

	// Prepare all quarantine mutations on a cloned document first so failed
	// Manager insertion never strips attachments or marks Quarantined prematurely.
	workDoc := doc.Clone()

	type indexedSpan struct {
		origIdx int
		start   int
	}
	var order []indexedSpan
	for i, s := range workDoc.Spans {
		if s.SessionID == sid {
			order = append(order, indexedSpan{origIdx: i, start: s.Start})
		}
	}
	if len(order) == 0 {
		return
	}
	slices.SortStableFunc(order, func(x, y indexedSpan) int {
		if x.start != y.start {
			if x.start > y.start {
				return -1
			}
			return 1
		}
		if x.origIdx > y.origIdx {
			return -1
		}
		if x.origIdx < y.origIdx {
			return 1
		}
		return 0
	})

	type quarantinedItem struct {
		segID uint64
		ref   ai.PendingReconfirmRef
	}
	var quarantined []quarantinedItem

	for _, ord := range order {
		idx := ord.origIdx
		span := &workDoc.Spans[idx]
		if workDoc.isSpanReconfirmResolved(*span) {
			span.DriftedAmbiguous = false
			if span.State == ComposerSpanAmbiguous {
				span.State = ComposerSpanDeleted
				span.Start, span.End = -1, -1
			}
			continue
		}
		hasIntactText := span.State == ComposerSpanIntact &&
			strings.TrimSpace(span.OriginalText) != "" &&
			span.Start >= 0 && span.End <= len(workDoc.Text) && span.End >= span.Start &&
			workDoc.Text[span.Start:span.End] == span.OriginalText
		isAmbiguous := span.State == ComposerSpanAmbiguous &&
			strings.TrimSpace(span.OriginalText) != "" &&
			span.Start >= 0 && span.End <= len(workDoc.Text) && span.End >= span.Start &&
			workDoc.Text[span.Start:span.End] == span.OriginalText
		hasAtts := workDoc.hasAttachmentsForSpan(span.SegmentID)

		if !hasIntactText && !isAmbiguous && !hasAtts {
			continue
		}
		if a.isRecoveredComposerSpanOriginValid(mgr, *span) {
			span.DriftedAmbiguous = false
			continue
		}

		originKey := span.reconfirmKey()
		// Origin drifted: strip ONLY this span's exclusive attachments (keeping
		// user-owned and multi-owner attachments intact).
		remainingAtts := workDoc.collectAndStripSpanAttachments(span.SegmentID)

		if isAmbiguous {
			// Ambiguous ownership: preserve visible composer text, require
			// explicit per-item confirmation, and block silent submission.
			span.DriftedAmbiguous = true
			if !span.Quarantined {
				qCopy := span.Item
				qCopy.Text = span.OriginalText
				qCopy.Attachments = remainingAtts
				if strings.TrimSpace(qCopy.Text) != "" || len(qCopy.Attachments) > 0 {
					quarantined = append(quarantined, quarantinedItem{
						segID: span.SegmentID,
						ref: ai.PendingReconfirmRef{
							EntryID:   strings.TrimSpace(qCopy.ID),
							OriginKey: originKey,
							Prompt:    qCopy,
						},
					})
					span.Quarantined = true
				}
			}
			continue
		}

		strippedText := false
		if hasIntactText {
			strippedText = workDoc.stripSpanAtIndex(idx)
		}

		qCopy := span.Item
		if !strippedText {
			// Text was deleted or edited by user: quarantine ONLY remaining
			// untouched attachments with empty Text (never resurrect deleted text).
			qCopy.Text = ""
		}
		qCopy.Attachments = remainingAtts
		if (strings.TrimSpace(qCopy.Text) != "" || len(qCopy.Attachments) > 0) && !span.Quarantined {
			quarantined = append(quarantined, quarantinedItem{
				segID: span.SegmentID,
				ref: ai.PendingReconfirmRef{
					EntryID:   strings.TrimSpace(qCopy.ID),
					OriginKey: originKey,
					Prompt:    qCopy,
				},
			})
			span.Quarantined = true
		}
	}

	if len(quarantined) > 0 {
		if mgr.IsClosed() || a.winClosed.Load() {
			return
		}
		slices.SortFunc(quarantined, func(x, y quarantinedItem) int {
			if x.segID < y.segID {
				return -1
			}
			if x.segID > y.segID {
				return 1
			}
			return 0
		})
		qRefs := make([]ai.PendingReconfirmRef, 0, len(quarantined))
		for _, q := range quarantined {
			qRefs = append(qRefs, q.ref)
		}
		_, listRev := mgr.AddPendingReconfirmEntriesWithOrigin(sid, qRefs...)
		if listRev == 0 && len(mgr.PendingReconfirmEntries(sid)) == 0 {
			// Insertion rejected (e.g. closed manager or stale DeleteEpoch):
			// leave doc un-quarantined instead of silently stripping.
			return
		}
		a.ai.sessionsDirty.Store(true)
	}

	// Refresh document session key to current mount epoch after reconciling spans
	// (every span's immutable Origin/OriginKey remains untouched).
	workDoc.SessionKey = a.currentComposerSessionKey(sid)
	if isActive {
		a.ai.composerDoc = workDoc
		a.syncFieldsFromComposerDoc(workDoc)
	} else {
		a.ai.drafts[sid] = chatDraft{
			text:        workDoc.Text,
			attachments: workDoc.LiveAttachments(),
			doc:         workDoc,
		}
	}
}

func (a *App) restoreQueuedPromptToComposerTracked(q ai.QueuedPrompt) (insertedText string, addedAtts []ai.ContextAttachment, dedupAtts []ai.ContextAttachment) {
	beforeAtts := slices.Clone(a.ai.attachments)
	if strings.TrimSpace(q.Text) != "" {
		insertedText = q.Text
		doc := a.syncComposerDocFromFields(a.ai.activeID, nil)
		if doc != nil {
			if strings.TrimSpace(doc.Text) == "" {
				doc.ApplyEdit(0, len(doc.Text), q.Text, ComposerEditRestore)
			} else {
				doc.ApplyEdit(0, 0, q.Text+"\n", ComposerEditRestore)
			}
			a.syncFieldsFromComposerDoc(doc)
		}
	}
	if len(q.Attachments) > 0 {
		if merged, added, dedup, ok := mergeConfirmedReconfirmAttachmentsTracked(beforeAtts, q.Attachments); ok {
			a.ai.attachments = merged
			a.syncComposerDocFromFields(a.ai.activeID, nil)
			addedAtts = added
			dedupAtts = dedup
		}
	}
	return insertedText, addedAtts, dedupAtts
}

func (a *App) restoreQueuedPromptToComposer(q ai.QueuedPrompt) {
	_, _, _ = a.restoreQueuedPromptToComposerTracked(q)
}

func (a *App) recallQueuedAIPrompt(c *ui.Context, sessionID, queueID string) {
	mgr := a.ai.mgr
	if mgr == nil {
		return
	}
	var frozenItem ai.QueuedItem
	hasFrozenItem := false
	for _, it := range mgr.QueuedItems(sessionID) {
		if it.Prompt.ID == queueID {
			frozenItem = it
			hasFrozenItem = true
			break
		}
	}
	removed, compatible, ok := mgr.RemoveQueuedFollowUpClassified(sessionID, queueID)
	if !ok {
		return
	}
	if !compatible {
		a.ai.sessionsDirty.Store(true)
		a.statusMsg = a.tr("目标后端或模型已变更，该待发消息与附件已转入待确认列表", "Target backend or model changed; pending message and attachments moved to re-confirmation list")
		return
	}
	var (
		snapPtr  *ai.Session
		spec     *ai.TargetSpec
		origin   unsentPromptOrigin
		targetID string
		runID    string
	)
	if snap, sOK := mgr.SessionSnapshot(sessionID); sOK {
		snapCopy := snap
		snapPtr = &snapCopy
		spec = a.linkedTargetForSession(snap)
	}
	if hasFrozenItem {
		var origOK bool
		origin, targetID, runID, origOK = unsentPromptOriginFromQueuedItem(frozenItem, snapPtr, spec)
		if !origOK {
			addPendingReconfirmEntriesIdempotent(mgr, sessionID, removed)
			a.ai.sessionsDirty.Store(true)
			a.statusMsg = a.tr("目标后端或模型已变更，该待发消息与附件已转入待确认列表", "Target backend or model changed; pending message and attachments moved to re-confirmation list")
			return
		}
	} else if snapPtr != nil {
		origin = captureUnsentPromptOriginWithMgr(mgr, *snapPtr, spec)
		if spec != nil {
			targetID = spec.TargetID
			runID = spec.RunID
		}
	}
	rec := RecoveredComposerItem{
		Item:     removed,
		Origin:   origin,
		TargetID: targetID,
		RunID:    runID,
	}
	if strings.TrimSpace(a.ai.activeID) != "" && strings.TrimSpace(a.ai.activeID) != strings.TrimSpace(sessionID) {
		a.recoverUnsentRecoveredItemsForSession(mgr, sessionID, []RecoveredComposerItem{rec}, false)
		return
	}
	if a.recoverUnsentRecoveredItemsForSessionCount(mgr, sessionID, []RecoveredComposerItem{rec}, false) == 0 {
		a.statusMsg = a.tr("附件已达上限或会话路由已变化，该待发消息已转入待确认列表", "Attachment limit reached or session route changed; pending message moved to re-confirmation list")
		return
	}
	a.ai.focusComposerEnd = true
	a.ai.composer.Focus(c)
	a.statusMsg = a.tr("已将待加入消息撤回至输入框", "Recalled pending message to composer")
}

func (a *App) stopAITurnPreservingQueue(sessionID string) {
	mgr := a.ai.mgr
	if mgr == nil {
		return
	}
	a.bumpParentStopEpoch(sessionID)
	a.setParentManuallyStopped(sessionID, true)
	a.cancelDelegationsForSession(sessionID)
	eligibleItems, quarantinedItems := mgr.CancelAndTakeQueuedItemsClassified(sessionID)
	if len(eligibleItems) > 1 {
		slices.SortStableFunc(eligibleItems, func(x, y ai.QueuedItem) int {
			if x.Seq < y.Seq {
				return -1
			}
			if x.Seq > y.Seq {
				return 1
			}
			return 0
		})
	}
	var (
		snapPtr *ai.Session
		spec    *ai.TargetSpec
	)
	if snap, _, _, ok := mgr.SnapshotSession(sessionID); ok {
		snapCopy := snap
		snapPtr = &snapCopy
		spec = a.linkedTargetForSession(snap)
	}

	recovered := make([]RecoveredComposerItem, 0, len(eligibleItems))
	quarantinedCount := len(quarantinedItems)
	var extraQuarantined []ai.QueuedPrompt

	for _, it := range eligibleItems {
		origin, tid, rid, origOK := unsentPromptOriginFromQueuedItem(it, snapPtr, spec)
		q := it.Prompt
		q.Attachments = slices.Clone(it.Prompt.Attachments)
		if !origOK {
			extraQuarantined = append(extraQuarantined, q)
			continue
		}
		recovered = append(recovered, RecoveredComposerItem{
			Item:     q,
			Origin:   origin,
			TargetID: tid,
			RunID:    rid,
		})
	}

	if snapPtr != nil && spec != nil {
		if pending, pendingMeta := a.takeLivePendingFollowUpsWithMeta(spec.TargetID); len(pending) > 0 {
			eligibleLive, staleLive, _, _, _, _ := resolveManagedLiveFollowUps(mgr, sessionID, pending, pendingMeta, snapPtr.BackendID)
			if len(staleLive) > 0 {
				extraQuarantined = append(extraQuarantined, staleLive...)
			}
			if len(eligibleLive) > 0 {
				fallbackOrigin := captureUnsentPromptOriginWithMgr(mgr, *snapPtr, spec)
				recovered = append(recovered, recoveredItemsFromManagedLiveFollowUps(eligibleLive, pendingMeta, spec.TargetID, spec.RunID, fallbackOrigin)...)
			}
		}
	}

	if len(extraQuarantined) > 0 {
		addPendingReconfirmEntriesIdempotent(mgr, sessionID, extraQuarantined...)
		quarantinedCount += len(extraQuarantined)
	}
	if quarantinedCount > 0 {
		a.ai.sessionsDirty.Store(true)
	}
	if len(recovered) > 0 {
		if strings.TrimSpace(a.ai.activeID) != "" && strings.TrimSpace(a.ai.activeID) != strings.TrimSpace(sessionID) {
			a.recoverUnsentRecoveredItemsForSession(mgr, sessionID, recovered, false)
			a.statusMsg = a.tr("已停止当前 AI 任务，未发送的补充已保留到该会话待确认列表", "Stopped AI task and saved pending follow-ups to that session's re-confirm list")
			return
		}
		beforePending := len(mgr.PendingReconfirmEntries(sessionID))
		restoredCount := a.recoverUnsentRecoveredItemsForSessionCount(mgr, sessionID, recovered, false)
		afterPending := len(mgr.PendingReconfirmEntries(sessionID))
		if afterPending > beforePending {
			quarantinedCount += afterPending - beforePending
		}
		if restoredCount > 0 {
			a.ai.focusComposerEnd = true
			if quarantinedCount > 0 {
				a.statusMsg = a.tr("已停止当前 AI 任务，兼容的补充已恢复到输入框，其余已转入待确认列表", "Stopped AI task: compatible follow-ups restored to composer; mismatched items moved to re-confirmation list")
			} else {
				a.statusMsg = a.tr("已停止当前 AI 任务，未发送的补充已保留到输入框", "Stopped AI task and restored pending follow-ups to composer")
			}
			return
		}
		a.statusMsg = a.tr("已停止当前 AI 任务，未发送的补充已转入待确认列表", "Stopped AI task; pending follow-ups moved to re-confirm list")
		return
	}
	if quarantinedCount > 0 {
		a.statusMsg = a.tr("已停止当前 AI 任务，目标变更前的未发补充已转入待确认列表", "Stopped AI task; pre-switch pending follow-ups moved to re-confirmation list")
		return
	}
	a.statusMsg = a.tr("已停止当前 AI 任务", "Stopped AI task")
}

func (a *App) aiQueuedPromptsStrip(c *ui.Context, p theme.Palette, sessionID string, items []ai.QueuedPrompt) {
	allDelivering := len(items) > 0
	for _, it := range items {
		if !it.Delivering {
			allDelivering = false
			break
		}
	}
	ui.Column(c.Key("ai-queued-bar")).FillWidth().Shrink(0).Padding(6, 10).Gap(4).
		Background(p.AIViolet.Alpha(0.08)).BorderWidth(1, 0, 0, 0).BorderColor(p.AIViolet.Alpha(0.28)).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Width(6).Height(6).Radius(3).Background(p.AIViolet).Shrink(0)
			if allDelivering {
				ui.Textf(c, a.tr("已送达本轮 (%d)", "Joining turn (%d)"), len(items)).
					FontSize(10.5).Bold().TextColor(p.AIViolet).Grow(1).MinWidth(0).SingleLine()
				ui.Text(c, a.tr("当前步骤结束后立即并入对话", "Will merge after current step")).
					FontSize(9.5).TextColor(p.TextDim).SingleLine()
			} else {
				ui.Textf(c, a.tr("待加入对话 (%d)", "Pending follow-up (%d)"), len(items)).
					FontSize(10.5).Bold().TextColor(p.AIViolet).Grow(1).MinWidth(0).SingleLine()
				ui.Text(c, a.tr("不打断执行 · ↑ 撤回编辑", "Won't interrupt · ↑ to edit")).
					FontSize(9.5).TextColor(p.TextDim).SingleLine()
			}
		})
		for idx, item := range items {
			q := item
			summary := strings.TrimSpace(q.Text)
			if nl := strings.IndexByte(summary, '\n'); nl >= 0 {
				summary = strings.TrimSpace(summary[:nl]) + "…"
			}
			ui.Row(c.Key("ai-queued-item-"+q.ID)).FillWidth().Padding(4, 6).Gap(5).AlignItems(ui.Center).
				Radius(5).Background(p.CardBg.Alpha(0.75)).BorderWidth(1).BorderColor(p.Border).Tooltip(q.Text).Children(func() {
				if len(items) > 1 {
					ui.Row(c).Height(16).Padding(0, 4).Center().Radius(3).Background(p.AIViolet.Alpha(0.14)).Shrink(0).Children(func() {
						ui.Textf(c, "#%d", idx+1).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
					})
				}
				ui.Text(c, summary).FontSize(11).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if len(q.Attachments) > 0 {
					ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.12)).Shrink(0).Children(func() {
						ui.Textf(c, "@%d", len(q.Attachments)).FontSize(9.5).TextColor(p.AIViolet).SingleLine()
					})
				}
				if q.Delivering {
					ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.14)).Shrink(0).Children(func() {
						ui.Text(c, a.tr("注入中", "Injecting")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
					})
					return
				}
				editBtn := ui.Row(c.Key("ai-q-edit-" + q.ID)).Width(20).Height(20).Center().Radius(4).Shrink(0).
					Cursor(ui.CursorPointer).Role(ui.RoleButton).
					Label(a.tr("撤回编辑", "Edit pending message")).
					Tooltip(a.tr("撤回至输入框继续编辑", "Recall to composer for editing"))
				if editBtn.Hovered() {
					editBtn.Background(p.Hover)
				}
				editBtn.Children(func() {
					theme.DrawIcon(c, theme.IconRename, 10, p.TextMuted)
				})
				if editBtn.Clicked() {
					a.recallQueuedAIPrompt(c, sessionID, q.ID)
				}

				rmBtn := ui.Row(c.Key("ai-q-rm-" + q.ID)).Width(20).Height(20).Center().Radius(4).Shrink(0).
					Cursor(ui.CursorPointer).Role(ui.RoleButton).
					Label(a.tr("移除待发消息", "Remove pending message")).
					Tooltip(a.tr("取消此条待加入消息", "Remove pending follow-up"))
				if rmBtn.Hovered() {
					rmBtn.Background(p.Error.Alpha(0.16))
				}
				rmBtn.Children(func() {
					theme.DrawIcon(c, theme.IconClose, 9.5, p.TextMuted)
				})
				if rmBtn.Clicked() {
					if _, ok := a.ai.mgr.RemoveQueuedFollowUp(sessionID, q.ID); ok {
						a.statusMsg = a.tr("已取消待加入消息", "Removed pending follow-up")
					}
				}
			})
		}
	})
}

func (a *App) aiPendingReconfirmStrip(c *ui.Context, p theme.Palette, sessionID string, entries []ai.QueuedPrompt) {
	if len(entries) == 0 || a.ai.mgr == nil {
		return
	}
	liveRefs, _, _ := a.ai.mgr.PendingReconfirmRefs(sessionID)
	aligned := alignPendingReconfirmRefs(liveRefs, entries)
	if len(aligned) == 0 {
		return
	}
	a.aiPendingReconfirmStripWithRefs(c, p, sessionID, aligned)
}

func (a *App) aiPendingReconfirmStripWithRefs(c *ui.Context, p theme.Palette, sessionID string, refs []ai.PendingReconfirmRef) {
	if len(refs) == 0 || a.ai.mgr == nil {
		return
	}
	actKind := ""
	var actRef ai.PendingReconfirmRef

	ui.Column(c.Key("ai-pending-reconfirm-strip")).FillWidth().Shrink(0).Padding(6, 8).Gap(5).
		Radius(theme.RadiusRow).Background(p.Warning.Alpha(0.08)).
		BorderWidth(1).BorderColor(p.Warning.Alpha(0.32)).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconAlert, 11, p.Warning)
			ui.Textf(c, a.tr("待重新确认的旧指令 (%d)", "Prompts Pending Re-confirmation (%d)"), len(refs)).
				FontSize(10.5).Bold().TextColor(p.Warning).Grow(1).MinWidth(0).SingleLine()
		})
		for i, ref := range refs {
			capturedRef := ref.Clone()
			item := capturedRef.Prompt
			verKey := fmt.Sprintf("%d-%s-%d-%d-%d", i, capturedRef.EntryID, capturedRef.OwnerSessionEpoch, capturedRef.ListRevision, capturedRef.EntryVersion)
			ui.Column(c.Key("ai-reconfirm-item-"+verKey)).FillWidth().Padding(5, 6).Gap(4).
				Radius(5).Background(p.CardBg.Alpha(0.82)).BorderWidth(1).BorderColor(p.Border).Children(func() {
				if txt := strings.TrimSpace(item.Text); txt != "" {
					ui.Text(c, txt).FontSize(11).TextColor(p.Text).FillWidth().MinWidth(0).Wrap()
				}
				if len(item.Attachments) > 0 {
					attNames := make([]string, 0, len(item.Attachments))
					for _, att := range item.Attachments {
						label := strings.TrimSpace(att.Label)
						path := strings.TrimSpace(att.Path)
						switch {
						case label != "" && path != "" && path != label:
							attNames = append(attNames, label+" ("+path+")")
						case path != "":
							attNames = append(attNames, path)
						case label != "":
							attNames = append(attNames, label)
						default:
							attNames = append(attNames, a.tr("未命名附件", "unnamed attachment"))
						}
					}
					ui.Text(c, a.tr("附件：", "Attachments: ")+strings.Join(attNames, "、")).
						FontSize(10).TextColor(p.TextMuted).FillWidth().MinWidth(0).Wrap()
					ui.Text(c, a.tr("来自原工作树的附件不会自动附加，请确认或重新选择", "Attachments from the prior worktree are not auto-attached; confirm or re-select.")).
						FontSize(10).TextColor(p.Warning).FillWidth().MinWidth(0).Wrap()
				}
				ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
					fillLabel := a.tr("填入草稿", "Fill Draft")
					fillBtn := ui.Row(c.Key("ai-reconfirm-fill-"+verKey)).Height(22).Shrink(0).Padding(0, 8).
						AlignItems(ui.Center).Radius(4).Background(p.AIViolet.Alpha(0.14)).
						BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.38)).Cursor(ui.CursorPointer).
						Role(ui.RoleButton).Label(fillLabel)
					if fillBtn.Hovered() {
						fillBtn.Background(p.AIViolet.Alpha(0.24))
					}
					fillBtn.Children(func() {
						ui.Text(c, fillLabel).FontSize(10.5).Bold().TextColor(p.AIViolet).SingleLine()
					})
					if fillBtn.Clicked() {
						actKind = "fill_text"
						actRef = capturedRef
					}

					if len(item.Attachments) > 0 {
						attLabel := a.tr("确认保留附件并填入", "Keep Attachments & Fill")
						attBtn := ui.Row(c.Key("ai-reconfirm-att-"+verKey)).Height(22).Shrink(0).Padding(0, 8).
							AlignItems(ui.Center).Radius(4).Background(p.Warning.Alpha(0.16)).
							BorderWidth(1).BorderColor(p.Warning.Alpha(0.42)).Cursor(ui.CursorPointer).
							Role(ui.RoleButton).Label(attLabel)
						if attBtn.Hovered() {
							attBtn.Background(p.Warning.Alpha(0.26))
						}
						attBtn.Children(func() {
							ui.Text(c, attLabel).FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
						})
						if attBtn.Clicked() {
							actKind = "fill_with_att"
							actRef = capturedRef
						}
					}

					dropLabel := a.tr("丢弃", "Discard")
					dropBtn := ui.Row(c.Key("ai-reconfirm-drop-"+verKey)).Height(22).Shrink(0).Padding(0, 8).
						AlignItems(ui.Center).Radius(4).Background(p.GroupBg).
						BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer).
						Role(ui.RoleButton).Label(dropLabel)
					if dropBtn.Hovered() {
						dropBtn.Background(p.Error.Alpha(0.14))
					}
					dropBtn.Children(func() {
						ui.Text(c, dropLabel).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
					})
					if dropBtn.Clicked() {
						actKind = "discard"
						actRef = capturedRef
					}
				})
			})
		}
	})

	if actKind == "" {
		return
	}
	switch actKind {
	case "fill_text":
		if _, ok := a.ResolvePendingRef(a.ai.mgr, sessionID, "", actRef, ReconfirmActionFillText); !ok {
			return
		}
		a.ai.focusComposerEnd = true
		a.ai.composer.Focus(c)
		a.statusMsg = a.tr("已将旧指令文本填入草稿（未自动附加原工作树附件）", "Inserted prompt text into draft (prior attachments were not auto-attached)")
	case "fill_with_att":
		if _, ok := a.ResolvePendingRef(a.ai.mgr, sessionID, "", actRef, ReconfirmActionFillWithAttach); !ok {
			a.statusMsg = a.tr("无法完整恢复待确认附件，已保留原草稿与待确认项", "Could not restore all confirmed attachments; kept draft and pending entry intact")
			a.notifyToast(a.tr("恢复附件失败", "Attachment Restore Failed"), a.statusMsg, "warning")
			return
		}
		a.ai.focusComposerEnd = true
		a.ai.composer.Focus(c)
		a.statusMsg = a.tr("已确认保留附件并将旧指令填入草稿", "Inserted prompt and confirmed attachments into draft")
	case "discard":
		if _, ok := a.ResolvePendingRef(a.ai.mgr, sessionID, "", actRef, ReconfirmActionDiscard); !ok {
			return
		}
		a.statusMsg = a.tr("已丢弃待重新确认的旧指令", "Discarded pending re-confirmation prompt")
	}
}

func (a *App) aiFollowUpBar(c *ui.Context, p theme.Palette, sess ai.Session, suggestions []ai.FollowUpSuggestion, pending bool) {
	ui.Row(c.Key("ai-followup-bar")).FillWidth().Padding(5, 8, 2, 8).Gap(4).Wrap().AlignItems(ui.Center).Children(func() {
		if pending {
			ui.Text(c, a.tr("生成追问…", "Suggesting…")).FontSize(10.5).TextColor(p.TextMuted)
		} else if suggestions[0].Source == "model" || suggestions[0].Source == "conversation" {
			ui.Text(c, a.tr("建议追问", "Ask next")).FontSize(10.5).TextColor(p.TextMuted)
		}
		for idx, item := range suggestions {
			s := item
			draft := s.Source == "model" || s.Source == "conversation"
			chip := ui.Row(c.Key(fmt.Sprintf("ai-followup-%s-%d", s.Source, idx))).Height(22).Padding(0, 8).Gap(4).
				AlignItems(ui.Center).Radius(11).Cursor(ui.CursorPointer).
				Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).
				Tooltip(s.Prompt)
			if draft {
				chip.Tooltip(a.tr("填入草稿 · ", "Insert into draft · ") + s.Prompt)
			}
			if s.Source == "native" || s.Source == "model" || s.SwitchToAgent {
				chip.Background(p.AIViolet.Alpha(0.10)).BorderColor(p.AIViolet.Alpha(0.32))
			}
			if chip.Hovered() {
				chip.Background(p.AIViolet.Alpha(0.20)).BorderColor(p.AIViolet.Alpha(0.5))
			}
			chip.Children(func() {
				icCol := p.TextMuted
				if s.Source == "native" || s.Source == "model" || s.SwitchToAgent {
					icCol = p.AIViolet
				}
				theme.DrawIcon(c, theme.IconAI, 9.5, icCol)
				ui.Text(c, s.Label).FontSize(10.5).TextColor(p.Text).SingleLine().Ellipsis("…").MinWidth(0)
			})
			if chip.Clicked() {
				a.acceptAIFollowUp(sess, s, !draft)
			}
		}
	})
}

func (a *App) aiComposerView(c *ui.Context, p theme.Palette, sess ai.Session, running, hasPending bool, sendGuard aiSessionSendGuard, caps ai.BackendCapabilities, suggestions []ai.FollowUpSuggestion) {
	// Auto-trigger `/` Slash Command Palette and `@` Context Picker as the user types!
	if a.ai.input != a.ai.lastObservedInput {
		if a.ai.input != a.ai.dismissedInlinePop {
			a.ai.dismissedInlinePop = ""
			if strings.HasPrefix(a.ai.input, "/") && !strings.ContainsAny(a.ai.input, " \t\n\r") {
				if a.ai.popover != "slash" {
					a.ai.slashDirty = true
				}
				a.ai.popover = "slash"
				a.ai.slashIdx = 0
				a.ai.atFromTyping = false
			} else if tok, ok := trailingAtToken(a.ai.input); ok {
				a.ai.popover = "at"
				a.ai.atQuery = tok
				a.ai.atFromTyping = true
			} else if a.ai.popover == "slash" {
				a.ai.popover = ""
			} else if a.ai.popover == "at" && a.ai.atFromTyping {
				a.ai.popover = ""
				a.ai.atFromTyping = false
			}
		}
	}

	ui.Column(c.Key("ai-composer-shell")).FillWidth().Shrink(0).Padding(8, 8, 8, 8).Gap(6).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		if sendGuard.blocked && sendGuard.readOnlyStrip != "" {
			ui.Column(c.Key("ai-composer-readonly-strip")).FillWidth().Padding(5, 8).Gap(4).
				Radius(theme.RadiusRow).Background(p.Warning.Alpha(0.09)).
				BorderWidth(1).BorderColor(p.Warning.Alpha(0.28)).Unselectable().Children(func() {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					theme.DrawIcon(c, theme.IconAlert, 11.5, p.Warning)
					ui.Text(c, sendGuard.readOnlyStrip).FontSize(10.5).TextColor(p.Warning).Grow(1).MinWidth(0).Wrap()
				})
				if sendGuard.canRebindWorktree {
					if sendGuard.rebindSummary != "" {
						ui.Text(c, sendGuard.rebindSummary).FontSize(10).TextColor(p.TextMuted).FillWidth().MinWidth(0).Wrap()
					}
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						rebindLabel := a.tr("重新绑定当前工作树", "Rebind Current Worktree")
						if strings.TrimSpace(sendGuard.rebindInstanceID) == "" {
							rebindLabel = a.tr("刷新工作树实例标识", "Refresh Worktree Instance ID")
						}
						btn := ui.Row(c.Key("ai-rebind-worktree-btn")).Height(22).Shrink(0).Padding(0, 8).AlignItems(ui.Center).
							Radius(4).Background(p.Warning.Alpha(0.18)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.45)).
							Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(rebindLabel)
						if btn.Hovered() {
							btn.Background(p.Warning.Alpha(0.28))
						}
						btn.Children(func() {
							ui.Text(c, rebindLabel).FontSize(10.5).Bold().TextColor(p.Warning).SingleLine()
						})
						if btn.Clicked() {
							pin := worktreeRebindPin{
								SessionID:          sess.ID,
								Workdir:            sendGuard.effectiveDir,
								RepoRoot:           sendGuard.effectiveRepo,
								ExpectedGitDir:     sendGuard.rebindGitDir,
								ExpectedBranch:     sendGuard.rebindBranch,
								HasBranchPin:       sendGuard.rebindHasBranch,
								ExpectedInstanceID: sendGuard.rebindInstanceID,
								RequireInstancePin: true,
							}
							if sendGuard.targetSpec != nil {
								pin.TargetID = strings.TrimSpace(sendGuard.targetSpec.TargetID)
								pin.RunID = strings.TrimSpace(sendGuard.targetSpec.RunID)
								pin.Version = sendGuard.targetSpec.Version
								pin.HasVersionPin = true
								if !isEmptyWorkspacePath(sendGuard.targetSpec.Workdir) {
									pin.Workdir = rawWorkspacePath(sendGuard.targetSpec.Workdir)
								}
								if !isEmptyWorkspacePath(sendGuard.targetSpec.RepoCanonicalID) {
									pin.RepoRoot = rawWorkspacePath(sendGuard.targetSpec.RepoCanonicalID)
								}
							} else if tid := strings.TrimSpace(sess.TargetID); tid != "" {
								pin.TargetID = tid
							}
							if err := a.rebindLegacyWorktreeTargetWithPin(pin); err != nil {
								a.ai.sessionsDirty.Store(true)
								a.statusMsg = err.Error()
								a.notifyToast(a.tr("重新绑定工作树失败", "Worktree Rebind Failed"), err.Error(), "error")
							} else {
								a.ai.sessionsDirty.Store(true)
								msg := a.tr("已重新绑定当前工作树，旧验证与会话授权已作废", "Rebound to current worktree; prior verification and approvals were reset.")
								if a.ai.mgr != nil && len(a.ai.mgr.PendingReconfirmEntries(sess.ID)) > 0 {
									msg = a.tr("已重新绑定当前工作树，待确认旧指令已保留在列表中，请手动确认后填入", "Rebound to current worktree; prior prompts remain in the pending re-confirmation list.")
								}
								a.statusMsg = msg
								a.notifyToast(a.tr("已重新绑定工作树", "Worktree Rebound"), msg, "ok")
							}
						}
					})
				}
			})
		}
		if a.ai.mgr != nil {
			if refs, _, _ := a.ai.mgr.PendingReconfirmRefs(sess.ID); len(refs) > 0 {
				a.aiPendingReconfirmStripWithRefs(c, p, sess.ID, refs)
			}
		}
		ui.Column(c.Key("ai-composer-card")).FillWidth().Radius(theme.RadiusBar).Background(p.GroupBg).
			BorderWidth(1).BorderColor(p.Border).Padding(6, 8).Gap(5).Children(func() {
			if load := a.ai.contextLoad; load != nil {
				if load.session != a.ai.activeID {
					a.ai.contextLoad = nil
				} else {
					a.pluginContextProgress(c, p, load)
				}
			}
			// Context chips row (removable)
			if len(a.ai.attachments) > 0 {
				removed := -1
				ui.Scroll(c.Key("ai-att-scroll")).FillWidth().MaxHeight(120).Shrink(0).Children(func() {
					ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
						for idx, att := range a.ai.attachments {
							if att.Kind == "image" {
								if a.chatImageTile(c, p, fmt.Sprintf("draft-image-%d", idx), att, true) {
									removed = idx
								}
								continue
							}
							tint := p.AIViolet
							chip := ui.Row(c.Key(fmt.Sprintf("ai-chip-%d-%s", idx, att.Label))).Height(22).MaxWidth(230).
								Padding(0, 6).Gap(4).AlignItems(ui.Center).Radius(4).
								Background(tint.Alpha(0.13)).BorderWidth(1).BorderColor(tint.Alpha(0.28))
							chip.Children(func() {
								label := a.fileAttachmentLabel(att)
								switch att.Kind {
								case "scheduled_run":
									theme.DrawIcon(c, theme.IconHistory, 10, tint)
								case "pr":
									theme.DrawIcon(c, theme.IconPR, 10, tint)
								case "file":
									theme.DrawIcon(c, theme.IconFile, 12, tint)
								case "dir":
									theme.DrawIcon(c, theme.IconFolder, 12, tint)
								default:
									label = "@" + label
								}
								tip := att.Path
								if tip == "" {
									tip = att.Label
								}
								ui.Text(c, label).FontSize(10.5).TextColor(tint).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(tip)
								rm := ui.Row(c.Key(fmt.Sprintf("ai-chip-rm-%d", idx))).Width(16).Height(16).Shrink(0).Center().Radius(3).Cursor(ui.CursorPointer).
									Role(ui.RoleButton).Label(a.tr("移除附件 ", "Remove attachment ") + att.Label)
								if rm.Hovered() {
									rm.Background(tint.Alpha(0.22))
								}
								rm.Children(func() { theme.DrawIcon(c, theme.IconClose, 8, tint) })
								if rm.Clicked() {
									removed = idx
								}
							})
						}
					})
				})
				if removed >= 0 {
					a.removeComposerAttachmentAt(sess.ID, removed)
				}
			}

			// Multi-line prompt input: Enter sends, Shift+Enter inserts a newline.
			chatFS := a.aiChatFontSize()
			composerH := min(float32(104), max(float32(62), chatFS*4.8))
			ui.Box(c).FillWidth().Height(composerH).Children(func() {
				ph := a.tr("输入任务，Enter 发送，⇧↵ 换行，`/` 命令，`@` 上下文…", "Type a task (Enter to send, ⇧↵ newline, / commands, @ context)…")
				if running {
					ph = a.tr("执行中，继续输入按 Enter 直接加入对话（不打断，↑ 撤回待发）…", "Running—press Enter to add without interrupting (↑ edits last pending)…")
				} else if !hasPending && len(suggestions) > 0 {
					ph = fmt.Sprintf(a.tr("💡 %s  (Tab 填入)", "💡 %s  (Tab to fill)"), suggestions[0].Prompt)
				}
				svc := c.Services()
				ta := ui.TextArea(c.Key("ai-composer-input"), &a.ai.input).Bind(&a.ai.composer).Fill().
					FontSize(chatFS).
					Label(a.tr("对话输入框", "Message input")).
					OnPaste(func(text string) bool { return a.pasteAIContent(svc, text) }).
					Background(ui.Transparent).BorderWidth(0).Placeholder(ph).
					OnTextKey(func(k ui.TextKey) bool {
						if a.ai.voice != nil && k.Key == ui.KeyEnter && k.Mods != ui.Shift {
							return true
						}
						// ⇧Tab toggles orthogonal Plan Mode cleanly.
						if k.Mods == ui.Shift && k.Key == ui.KeyTab {
							a.toggleAIPlanMode(sess)
							return true
						}
						// Shift+Enter inserts a newline inside the multi-line composer.
						if k.Mods == ui.Shift && k.Key == ui.KeyEnter {
							return false
						}
						cur := k.Text()
						// Up arrow in an empty composer recalls the latest pending follow-up
						// into the composer for editing (matching Claude Code TUI), verifying
						// backend/model/ContextEpoch compatibility so mismatched attachments
						// are quarantined instead of restored into the live composer.
						if k.Mods == 0 && k.Key == ui.KeyUp && running && a.ai.popover == "" &&
							strings.TrimSpace(cur) == "" && a.ai.mgr != nil {
							queuedSnap := a.ai.mgr.QueuedItems(sess.ID)
							if popped, compatible, ok := a.ai.mgr.PopLastQueuedFollowUpClassified(sess.ID); ok {
								if !compatible {
									a.ai.sessionsDirty.Store(true)
									a.statusMsg = a.tr("目标后端或模型已变更，该待发消息与附件已转入待确认列表", "Target backend or model changed; pending message and attachments moved to re-confirmation list")
									return true
								}
								var (
									snapPtr  *ai.Session
									spec     *ai.TargetSpec
									origin   unsentPromptOrigin
									targetID string
									runID    string
								)
								if curSnap, sOK := a.ai.mgr.SessionSnapshot(sess.ID); sOK {
									snapCopy := curSnap
									snapPtr = &snapCopy
									spec = a.linkedTargetForSession(curSnap)
								}
								hasFrozenItem := false
								for i := len(queuedSnap) - 1; i >= 0; i-- {
									if queuedSnap[i].Prompt.ID == popped.ID {
										var origOK bool
										origin, targetID, runID, origOK = unsentPromptOriginFromQueuedItem(queuedSnap[i], snapPtr, spec)
										hasFrozenItem = true
										if !origOK {
											addPendingReconfirmEntriesIdempotent(a.ai.mgr, sess.ID, popped)
											a.ai.sessionsDirty.Store(true)
											return true
										}
										break
									}
								}
								if !hasFrozenItem && snapPtr != nil {
									origin = captureUnsentPromptOriginWithMgr(a.ai.mgr, *snapPtr, spec)
									if spec != nil {
										targetID = spec.TargetID
										runID = spec.RunID
									}
								}
								rec := RecoveredComposerItem{
									Item:     popped,
									Origin:   origin,
									TargetID: targetID,
									RunID:    runID,
								}
								if a.recoverUnsentRecoveredItemsForSessionCount(a.ai.mgr, sess.ID, []RecoveredComposerItem{rec}, false) == 0 {
									return true
								}
								k.SetText(a.ai.input)
								a.ai.focusComposerEnd = true
								return true
							}
						}
						// Slash command palette navigation & execution.
						if a.ai.popover == "slash" && (k.Mods == 0 || (k.Mods == ui.Cmd && k.Key == ui.KeyEnter)) {
							allCmds := a.refreshAISlashCommands(a.aiEffectiveScope(sess))
							q := strings.TrimPrefix(strings.TrimSpace(cur), "/")
							filtered := ai.FilterSlashCommands(allCmds, q)
							if len(filtered) > 0 {
								if a.ai.slashIdx >= len(filtered) || a.ai.slashIdx < 0 {
									a.ai.slashIdx = 0
								}
								switch k.Key {
								case ui.KeyDown:
									a.ai.slashIdx = (a.ai.slashIdx + 1) % len(filtered)
									return true
								case ui.KeyUp:
									a.ai.slashIdx = (a.ai.slashIdx - 1 + len(filtered)) % len(filtered)
									return true
								case ui.KeyTab:
									chosen := filtered[a.ai.slashIdx]
									next := "/" + chosen.Name + " "
									a.setComposerTextProgrammatic(next, ComposerEditProgram)
									a.ai.popover = ""
									k.SetText(next)
									return true
								case ui.KeyEnter:
									chosen := filtered[a.ai.slashIdx]
									if hasPending {
										if chosen.Name == "mcp" {
											a.ai.input = cur
											a.syncComposerDocFromFields(sess.ID, nil)
											a.activateSlashCommandItem(sess, chosen)
											k.SetText(a.ai.input)
										}
										return true
									}
									a.ai.input = cur
									a.syncComposerDocFromFields(sess.ID, nil)
									a.activateSlashCommandItem(sess, chosen)
									k.SetText(a.ai.input)
									return true
								}
							}
						}
						// Tab fills the top ghost prompt suggestion when composer is idle & empty.
						if k.Mods == 0 && k.Key == ui.KeyTab && !running && !hasPending &&
							a.ai.popover == "" && strings.TrimSpace(cur) == "" && len(suggestions) > 0 {
							a.acceptAIFollowUp(sess, suggestions[0], false)
							k.SetText(a.ai.input)
							return true
						}
						// Plain Enter (or ⌘↵ when no approval card is pending) sends the message!
						if k.Key == ui.KeyEnter && (k.Mods == 0 || k.Mods == ui.Cmd) {
							if hasPending {
								if k.Mods == 0 && a.tryHandleReadOnlyMCPSlash(sess, cur) {
									k.SetText(a.ai.input)
								}
								return true
							}
							a.ai.input = cur
							a.syncComposerDocFromFields(sess.ID, nil)
							a.submitAIComposer()
							k.SetText(a.ai.input)
							return true
						}
						return false
					})

				// Synchronize ComposerDocument with TextArea's observed text and selection
				// (skipping intermediate IME preedit frames).
				if !ta.Composing() {
					rStart, rEnd := ta.TextSelection()
					curBStart, curBEnd := runeRangeToByteRange(a.ai.input, rStart, rEnd)
					var sel *composerSelectionTransition
					if doc := a.ai.composerDoc; doc != nil && doc.SessionKey.SessionID == strings.TrimSpace(sess.ID) {
						sel = &composerSelectionTransition{
							PrevStart:    doc.LastSelStart,
							PrevEnd:      doc.LastSelEnd,
							HasPrev:      doc.HasLastSel,
							CurStart:     curBStart,
							CurEnd:       curBEnd,
							HasCur:       true,
							WidgetEdited: ta.Changed(),
						}
					}
					doc := a.syncComposerDocFromFields(sess.ID, sel)
					if doc != nil {
						doc.RecordSelection(curBStart, curBEnd)
					}
				}

				if a.ai.focusComposerEnd {
					a.ai.focusComposerEnd = false
					a.ai.composer.Focus(c)
					end := len([]rune(a.ai.input))
					ta.SetTextSelection(end, end)
					if doc := a.ai.composerDoc; doc != nil {
						doc.RecordSelection(len(a.ai.input), len(a.ai.input))
					}
				}
			})

			if a.ai.voice != nil {
				a.voiceControls(c, p, a.ai.voice)
				return
			}
			// Bottom toolbar inside composer card (agent-desk / Codex / Cursor style):
			// [/] [@] [Model · Effort · Perm ▾] [⚡] [Scope ▾] .... [tok] [Send/Stop]
			preset := a.activeAIPresetFor(sess.BackendID)
			var activeBackend ai.Backend
			if a.ai.mgr != nil {
				activeBackend = a.ai.mgr.Backend(sess.BackendID)
			}
			models := ai.RecommendedModelsForBackend(activeBackend, preset, a.ai.fetchedModelsByID[sess.BackendID])
			efforts, fastTier := ai.EffortsForModel(models, sess.BackendKind, sess.Model)
			fastOn := ai.IsFastServiceTier(sess.ServiceTier)

			modelControls := func() {
				// Unified Session Settings Pill: [Model · Effort · Permission/Plan ▾]
				modelDisp := shortModelDisplay(models, sess.Model)
				effortDisp := ""
				if len(efforts) > 0 && strings.TrimSpace(sess.Effort) != "" {
					effortDisp = sess.Effort
				}
				effApproval := a.effectiveSessionApproval(sess)
				permDisp := permissionShortLabel(effApproval, a.cfg.Locale == "en")
				permCol := p.TextMuted
				if sess.Mode == ai.ModePlan {
					permDisp = "Plan"
					permCol = p.Accent
				} else if sess.Mode == ai.ModeAsk {
					permDisp = "Ask"
					permCol = p.TextMuted
				} else if effApproval == ai.ApprovalBypass {
					permCol = p.Warning
				}

				setBtn := ui.Row(c.Key("ai-session-settings-trigger")).Height(22).Padding(0, 6).Gap(4).
					AlignItems(ui.Center).Radius(5).MinWidth(0).Shrink(1).Cursor(ui.CursorPointer).
					Tooltip(a.tr("模型、思考强度、Fast、Plan 与权限设置 (/model)", "Model, Effort, Fast, Plan & Permission (/model)"))
				if a.ai.popover == "settings" {
					setBtn.Background(p.Selected)
				} else if setBtn.Hovered() {
					setBtn.Background(p.Hover)
				}
				setBtn.Children(func() {
					ui.Text(c, modelDisp).FontSize(11).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
					if effortDisp != "" {
						ui.Text(c, effortDisp).FontSize(10.5).TextColor(p.TextDim).Shrink(0).SingleLine()
					}
					ui.Text(c, "·").FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
					pTxt := ui.Text(c, permDisp).FontSize(10.5).TextColor(permCol).Shrink(0).SingleLine()
					if effApproval == ai.ApprovalBypass || sess.Mode == ai.ModePlan {
						pTxt.Bold()
					}
					theme.DrawIcon(c, theme.IconChevD, 8, p.TextDim)
				})
				if setBtn.Clicked() {
					if a.ai.popover == "settings" {
						a.ai.popover = ""
					} else {
						a.ai.popover = "settings"
						a.ai.customModelInput = sess.Model
						a.ai.customModelOpen = false
						a.ai.fetchModelsErr = ""
					}
				}

				// 1-Click Fast Mode Lightning Toggle (Codex / OpenAI Priority / Claude Fast!)
				if caps.SupportsServiceTier && fastTier != "" {
					fTip := a.tr("开启 ⚡ Fast 低延迟模式 (/fast)", "Enable ⚡ Fast Mode (/fast)")
					if fastOn {
						fTip = a.tr("⚡ Fast 模式已开启（点击关闭）", "⚡ Fast Mode ON (click to turn off)")
					}
					fastBtn := ui.Row(c.Key("ai-fast-toggle")).Height(22).Shrink(0).Padding(0, 5).Gap(2).AlignItems(ui.Center).
						Radius(5).Cursor(ui.CursorPointer).Tooltip(fTip)
					if fastOn {
						fastBtn.Background(p.Warning.Alpha(0.18)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.45))
					} else if fastBtn.Hovered() {
						fastBtn.Background(p.Hover)
					}
					fastBtn.Children(func() {
						col := p.TextDim
						if fastOn {
							col = p.Warning
						}
						lbl := "⚡"
						if fastOn {
							lbl = "⚡ Fast"
						}
						t := ui.Text(c, lbl).FontSize(10.5).TextColor(col).SingleLine()
						if fastOn {
							t.Bold()
						}
					})
					if fastBtn.Clicked() {
						a.setAIFastMode(sess, !fastOn)
					}
				}

				// Multi-root Scope selector (only when multi-root workspace is active!)
				if a.eng != nil && (a.eng.IsMultiRoot() || sess.ScopeRoot != "" || sess.FollowActiveFile) {
					scopeLabel := a.aiScopeLabel(sess)
					scBtn := ui.Row(c.Key("ai-scope-trigger")).Height(22).Padding(0, 5).Gap(3).AlignItems(ui.Center).
						Radius(5).Background(p.AIViolet.Alpha(.12)).Cursor(ui.CursorPointer).Tooltip(scopeLabel)
					if scBtn.Hovered() {
						scBtn.Background(p.Hover)
					}
					scBtn.Children(func() {
						theme.DrawIcon(c, theme.IconFolder, 10, p.AIViolet)
						ui.Text(c, scopeLabel).FontSize(10.5).TextColor(p.AIViolet).SingleLine().MinWidth(0).MaxWidth(min(178, a.ai.width*.37)).Ellipsis("…")
						theme.DrawIcon(c, theme.IconChevD, 8, p.AIViolet)
					})
					if scBtn.Clicked() {
						if a.ai.popover == "scope" {
							a.ai.popover = ""
						} else {
							a.ai.popover = "scope"
						}
					}
				}

			}
			ctxUsed, ctxWin, ctxPct, ctxEst := a.aiSessionContextStats(sess)
			hasFollowUpBtn := running && (strings.TrimSpace(a.ai.input) != "" || len(a.ai.attachments) > 0)
			twoRows := a.ai.width < 460 || (a.ai.width < 560 && (hasFollowUpBtn || hasPending || ctxPct >= 75 || a.eng.IsMultiRoot() || a.aiMCPHasNotice(sess)))
			if twoRows {
				ui.Row(c.Key("ai-toolbar-options")).FillWidth().Height(22).Gap(3).AlignItems(ui.Center).Children(modelControls)
			}

			ui.Row(c).FillWidth().Height(30).Gap(3).AlignItems(ui.Center).Children(func() {
				// / Slash Commands trigger
				slashBtn := ui.Row(c.Key("ai-slash-trigger")).Height(22).Shrink(0).Padding(0, 5).Center().
					Radius(5).Cursor(ui.CursorPointer).Tooltip(a.tr("斜杠命令 (输入 / 唤起)", "Slash Commands (type /)"))
				if a.ai.popover == "slash" {
					slashBtn.Background(p.Selected)
				} else if slashBtn.Hovered() {
					slashBtn.Background(p.Hover)
				}
				slashBtn.Children(func() {
					ui.Text(c, "/").FontSize(11.5).Bold().TextColor(p.TextMuted).SingleLine()
				})
				if slashBtn.Clicked() {
					if a.ai.popover == "slash" {
						a.ai.popover = ""
					} else {
						a.ai.popover = "slash"
						a.ai.slashIdx = 0
						a.ai.slashDirty = true
					}
				}

				// @ Context Picker trigger
				atBtn := ui.Row(c.Key("ai-at-trigger")).Height(22).Shrink(0).Padding(0, 5).Center().
					Radius(5).Cursor(ui.CursorPointer).Tooltip(a.tr("附加上下文 (输入 @ 唤起)", "Attach Context (type @)"))
				if a.ai.popover == "at" {
					atBtn.Background(p.Selected)
				} else if atBtn.Hovered() {
					atBtn.Background(p.Hover)
				}
				atBtn.Children(func() {
					ui.Text(c, "@").FontSize(11.5).Bold().TextColor(p.TextMuted).SingleLine()
				})
				if atBtn.Clicked() {
					if a.ai.popover == "at" {
						a.ai.popover = ""
						a.ai.atFromTyping = false
					} else {
						a.ai.popover = "at"
						a.ai.atQuery = ""
						a.ai.atFromTyping = false
					}
				}

				a.attachmentPickerButton(c, p)

				// Quiet parallel agent delegation trigger (Plan A calm entry point)
				delBtn := ui.Row(c.Key("ai-delegate-trigger")).Height(22).Shrink(0).Padding(0, 6).Gap(3).
					AlignItems(ui.Center).Radius(5).Cursor(ui.CursorPointer).
					Role(ui.RoleButton).Label(a.tr("派并行代理", "Delegate")).
					Tooltip(a.withShortcutHint(a.tr("派发任务给并行代理", "Delegate to parallel agent"), keymap.ActionDelegateAgent))
				if a.ai.delegateModalOpen {
					delBtn.Background(p.Selected)
				} else if delBtn.Hovered() {
					delBtn.Background(p.Hover)
				}
				delBtn.Children(func() {
					lbl := a.tr("↗ 派并行代理", "↗ Delegate")
					if a.ai.width < 340 {
						lbl = "↗"
					}
					ui.Text(c, lbl).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
				})
				if delBtn.Clicked() {
					a.openAIDelegateModal("")
				}

				if !twoRows {
					modelControls()
				}

				ui.Box(c).Grow(1)

				a.aiMCPStatusPill(c, p, sess)

				// Context Window Usage Meter (always visible, clickable for details & /compact)
				highCtx := ctxPct >= 75
				critCtx := ctxPct >= 90
				ctxLabel := fmt.Sprintf("%d%%", ctxPct)
				if sess.ContextUsed == 0 && caps.SupportsTokenCount && sess.InputTokens+sess.OutputTokens > 0 {
					ctxLabel = formatTokenCount(sess.InputTokens + sess.OutputTokens)
				} else if ctxEst {
					ctxLabel = fmt.Sprintf("~%d%%", ctxPct)
				}
				var ctxTip string
				switch {
				case sess.ContextUsed > 0:
					ctxTip = fmt.Sprintf(a.tr("上下文窗口已用 %s / %s (%d%%) · 点击查看详情", "Context window: %s / %s (%d%%) · Click for details"),
						formatTokenCount(ctxUsed), formatTokenCount(ctxWin), ctxPct)
				case ctxEst:
					ctxTip = fmt.Sprintf(a.tr("上下文估算已用 ~%s / %s (~%d%%) · 点击查看详情", "Estimated context: ~%s / %s (~%d%%) · Click for details"),
						formatTokenCount(ctxUsed), formatTokenCount(ctxWin), ctxPct)
				default:
					ctxTip = fmt.Sprintf(a.tr("上下文窗口 0 / %s (0%%) · 点击查看当前注入上下文", "Context window: 0 / %s (0%%) · Click to inspect context"),
						formatTokenCount(ctxWin))
				}
				if sess.ContextWindow <= 0 || sess.WindowEstimated {
					ctxTip += a.tr(" · 容量为估算值", " · Estimated capacity")
				}
				meter := ui.Row(c.Key("ai-ctx-meter")).Width(26).Height(26).Center().Shrink(0).Radius(13).
					Role(ui.RoleButton).Label(a.tr("上下文用量 ", "Context usage ") + ctxLabel).Cursor(ui.CursorPointer).Tooltip(ctxTip)
				if a.ai.popover == "context" {
					meter.Background(p.Selected)
				} else if meter.Hovered() {
					meter.Background(p.Hover)
				}
				ringColor := p.AIViolet
				if critCtx {
					ringColor = p.Error
				} else if highCtx {
					ringColor = p.Warning
				}
				meter.Children(func() { agentContextRing(c, p, ringColor, ctxPct) })
				if meter.Clicked() {
					if a.ai.popover == "context" {
						a.ai.popover = ""
					} else {
						a.ai.projectRulesRoot = ""
						a.ai.slashDirty = true
						a.ai.popover = "context"
					}
				}
				if highCtx && !running && !hasPending {
					if wincColoredIconBtn(c, p, "ai-ctx-compact", theme.IconCompactContext, 24, p.Warning, a.tr("压缩上下文", "Compact context")) {
						if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
							a.tryHandleSlashSubmit(rt.Session, "compact", "")
						}
					}
				}

				// Send / Queue / Stop button (Reviewer #3 & #7!)
				if hasPending {
					label := a.tr("先处理确认", "Resolve first")
					ui.Box(c.Key("ai-send-blocked")).Width(26).Height(26).Center().Role(ui.RoleButton).Disabled(true).Label(label).Tooltip(label).Children(func() {
						theme.DrawIcon(c, theme.IconAlert, 15, p.Warning)
					})
				} else if running {
					if a.ai.filePick == nil && (strings.TrimSpace(a.ai.input) != "" || len(a.ai.attachments) > 0) {
						qBtn := ui.Row(c.Key("ai-queue-btn")).Width(24).Height(24).Center().Shrink(0).
							Radius(12).Background(p.AIViolet).Cursor(ui.CursorPointer).
							Role(ui.RoleButton).
							Label(a.tr("加入对话", "Add to conversation")).
							Tooltip(a.tr("直接加入当前对话，不打断执行 (Enter)", "Add to conversation without interrupting (Enter)"))
						if qBtn.Hovered() {
							qBtn.Background(p.AIViolet.Alpha(0.86))
						}
						qBtn.Children(func() {
							theme.DrawIcon(c, theme.IconQueuePrompt, 14, p.OnAccent)
						})
						if qBtn.Clicked() {
							a.submitAIComposer()
						}
					}
					stopLabel := a.tr("停止当前任务", "Stop current task")
					stopBtn := ui.Row(c.Key("ai-stop-btn")).Width(28).Height(28).Center().Shrink(0).
						Role(ui.RoleButton).Label(stopLabel).Tooltip(stopLabel).Radius(14).
						Background(p.Error.Alpha(0.16)).BorderWidth(1).BorderColor(p.Error.Alpha(0.45)).Cursor(ui.CursorPointer)
					if stopBtn.Hovered() {
						stopBtn.Background(p.Error.Alpha(0.28))
					}
					stopBtn.Children(func() { theme.DrawIcon(c, theme.IconStop, 16, p.Error) })
					if stopBtn.Clicked() {
						a.stopAITurnPreservingQueue(sess.ID)
					}
				} else {
					if (voice.Supported || a.ai.voiceRunner != nil) && wincIconBtn(c, p, "ai-voice", theme.IconMicrophone, 26, false, false, a.tr("语音输入", "Voice input")) {
						a.startVoice()
					}
					canSend := !sendGuard.blocked && a.ai.contextLoad == nil && a.ai.filePick == nil && (strings.TrimSpace(a.ai.input) != "" || len(a.ai.attachments) > 0)
					sendBtn := ui.Row(c.Key("ai-send-btn")).Width(28).Height(28).Center().Shrink(0).
						Radius(14).Role(ui.RoleButton).Label(a.tr("发送消息", "Send message")).
						Tooltip(a.tr("发送消息 (Enter)", "Send message (Enter)")).Disabled(!canSend)
					if canSend {
						sendBtn.Background(p.Accent).Cursor(ui.CursorPointer)
						if sendBtn.Hovered() {
							sendBtn.Background(p.Accent.Alpha(0.86))
						}
					} else {
						sendBtn.Background(p.Hover)
					}
					sendBtn.Children(func() {
						fg := p.TextDim
						if canSend {
							fg = p.OnAccent
						}
						theme.DrawIcon(c, theme.IconSend, 16, fg)
					})
					if canSend && sendBtn.Clicked() {
						a.submitAIComposer()
					}
				}
			})
		})
	})
}

func formatTokenCount(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.2fM tok", float64(n)/1_000_000.0)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk tok", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d tok", n)
}

func formatCompactTokens(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000.0)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d", n)
}

func (a *App) aiSessionContextStats(sess ai.Session) (used int, winSize int, pct int, estimated bool) {
	winSize = sess.ContextWindow
	if winSize <= 0 {
		if sess.BackendKind == ai.BackendClaudeCLI {
			winSize = ai.ClaudeContextEstimate(a.claudeContextModel(sess))
		} else {
			winSize = ai.EstimateContextWindow(sess.Model)
		}
	}
	used, estimated = ai.EstimateSessionContextUsed(sess)
	if used > 0 {
		pct = int(math.Round(float64(used) * 100.0 / float64(winSize)))
		if pct < 1 {
			pct = 1
		}
		if pct > 100 {
			pct = 100
		}
	}
	return used, winSize, pct, estimated
}

// -----------------------------------------------------------------------------
// Floating Popovers inside AI Agent Island
// -----------------------------------------------------------------------------

func (a *App) aiSessionsPopover(c *ui.Context, p theme.Palette, current ai.Session) {
	if a.ai.sessionsDirty.Swap(false) || a.ai.sessionsCache == nil {
		wsList := a.ai.mgr.Store().List(a.eng.RootDir(), "")
		a.ai.sessionsWSCount = len(wsList)
		if a.ai.sessionsScope == 0 {
			a.ai.sessionsCache = wsList
		} else {
			a.ai.sessionsCache = a.ai.mgr.Store().List("", "")
		}
	}

	wsCount := a.ai.sessionsWSCount

	ui.Box(c.Key("ai-sessions-backdrop")).Absolute().Fill().Children(func() {
		// Dismiss area below popover
		dim := ui.Box(c.Key("ai-sessions-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.14))
		if dim.Clicked() {
			a.ai.popover = ""
		}

		ui.Column(c.Key("ai-sessions-pop")).Absolute().Top(42).Left(8).Right(8).MaxHeight(460).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.95), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 12, 32, 0, ui.RGBA(0, 0, 0, 0.28)).Clip().Children(func() {
			// Search input + scope tabs
			ui.Column(c).FillWidth().Padding(8, 8, 6, 8).Gap(6).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.TextInput(c.Key("ai-sess-search"), &a.ai.sessionsQuery).FillWidth().AutoFocus().
					Placeholder(a.tr("搜索对话标题、文件或内容…", "Search conversations…"))
				ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
					tabBtn := func(idx int, label string) {
						active := a.ai.sessionsScope == idx
						b := ui.Row(c.Key(fmt.Sprintf("ai-sscope-%d", idx))).Height(22).Padding(0, 8).Center().
							Radius(5).Cursor(ui.CursorPointer)
						if active {
							b.Background(p.AIViolet.Alpha(0.16))
						} else if b.Hovered() {
							b.Background(p.Hover)
						}
						b.Children(func() {
							t := ui.Text(c, label).FontSize(11).SingleLine()
							if active {
								t.Bold().TextColor(p.AIViolet)
							} else {
								t.TextColor(p.TextMuted)
							}
						})
						if b.Clicked() && a.ai.sessionsScope != idx {
							a.ai.sessionsScope = idx
							a.ai.sessionsDirty.Store(true)
						}
					}
					tabBtn(0, fmt.Sprintf(a.tr("当前工作区 (%d)", "This Workspace (%d)"), wsCount))
					tabBtn(1, a.tr("全部项目", "All Projects"))
					ui.Box(c).Grow(1)
					impBtn := ui.Row(c.Key("ai-pop-import")).Height(22).Padding(0, 7).Gap(3).AlignItems(ui.Center).
						Radius(5).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer).
						Tooltip(a.tr("按项目导入本机 Claude / Codex 历史对话 (/import)", "Import local Claude / Codex conversations by project (/import)"))
					if impBtn.Hovered() {
						impBtn.Background(p.Hover)
					}
					impBtn.Children(func() {
						ui.Text(c, a.tr("导入", "Import")).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
					})
					if impBtn.Clicked() {
						a.openAIImportHistoryModal()
					}
					newBtn := ui.Row(c.Key("ai-pop-new")).Height(22).Padding(0, 7).Gap(3).AlignItems(ui.Center).
						Radius(5).Background(p.AIViolet).Cursor(ui.CursorPointer)
					newBtn.Children(func() {
						theme.DrawIcon(c, theme.IconPlus, 10, p.OnAccent)
						ui.Text(c, a.tr("新建", "New")).FontSize(10.5).Bold().TextColor(p.OnAccent).SingleLine()
					})
					if newBtn.Clicked() {
						a.newAIDraftSession()
					}
				})
			})

			// Grouped session list
			q := strings.ToLower(strings.TrimSpace(a.ai.sessionsQuery))
			var pinned, today, yesterday, earlier []ai.SessionSummary
			now := time.Now()
			y0, m0, d0 := now.Date()
			todayStart := time.Date(y0, m0, d0, 0, 0, 0, 0, now.Location())
			yestStart := todayStart.AddDate(0, 0, -1)

			for _, s := range a.ai.sessionsCache {
				if q != "" {
					hay := strings.ToLower(s.Title + " " + s.PreviewText + " " + s.WorkspaceName + " " + s.Model)
					if !strings.Contains(hay, q) {
						continue
					}
				}
				switch {
				case s.Pinned:
					pinned = append(pinned, s)
				case !s.UpdatedAt.Before(todayStart):
					today = append(today, s)
				case !s.UpdatedAt.Before(yestStart):
					yesterday = append(yesterday, s)
				default:
					earlier = append(earlier, s)
				}
			}

			ui.Scroll(c.Key("ai-sess-list-scroll")).Grow(1).FillWidth().MaxHeight(340).TrackScroll(&a.ai.sessionsScroll).Children(func() {
				ui.Column(c).FillWidth().Padding(6, 6).Gap(4).Children(func() {
					if len(pinned)+len(today)+len(yesterday)+len(earlier) == 0 {
						ui.Box(c).FillWidth().Padding(18, 10).Center().Children(func() {
							ui.Text(c, a.tr("暂无历史对话，发送首条消息后自动保存", "No saved conversations yet")).
								FontSize(11.5).TextColor(p.TextDim)
						})
						return
					}
					renderGroup := func(gKey, heading string, items []ai.SessionSummary) {
						if len(items) == 0 {
							return
						}
						ui.Text(c, heading).FontSize(10).Bold().TextColor(p.TextDim).Padding(4, 6, 2, 6)
						for _, item := range items {
							a.aiSessionListRow(c, p, item, item.ID == current.ID)
						}
						_ = gKey
					}
					renderGroup("pinned", a.tr("已置顶", "PINNED"), pinned)
					renderGroup("today", a.tr("今天", "TODAY"), today)
					renderGroup("yesterday", a.tr("昨天", "YESTERDAY"), yesterday)
					renderGroup("earlier", a.tr("更早", "EARLIER"), earlier)
				})
			})
		})
	})
}

func (a *App) beginAIRename(root, id, title string) {
	a.ai.popover = ""
	a.ai.renamingID, a.ai.renameRoot = id, root
	a.ai.renameInput, a.ai.renameError = title, ""
	a.ai.selectTitle = true
}

func (a *App) aiRenameDialog(c *ui.Context, p theme.Palette) {
	open := true
	wincDialog(c, p, &open, 380, 0, true, func() {
		ui.Column(c).FillWidth().Padding(16).Gap(12).Children(func() {
			ui.Text(c, a.tr("重命名对话", "Rename conversation")).Bold().TextColor(p.Text)
			inp := ui.TextInput(c.Key("ai-title-"+a.ai.renamingID), &a.ai.renameInput).
				Label(a.tr("对话标题", "Conversation title")).FillWidth().AutoFocus()
			if a.ai.selectTitle {
				inp.SetTextSelection(0, len([]rune(a.ai.renameInput)))
				a.ai.selectTitle = false
			}
			if a.ai.renameError != "" {
				ui.Text(c, a.ai.renameError).FontSize(11).TextColor(p.Error).Wrap()
			}
			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "ai-rename-cancel", a.tr("取消", "Cancel"), false) {
					open = false
				}
				save := wincPillBtn(c, p, "ai-rename-save", a.tr("保存", "Save"), true)
				if !open || !(inp.Submitted() || save) {
					return
				}
				if strings.TrimSpace(a.ai.renameInput) == "" {
					a.ai.renameError = a.tr("请输入对话标题", "Enter a conversation title")
					return
				}
				if err := a.ai.mgr.RenameSession(a.ai.renameRoot, a.ai.renamingID, a.ai.renameInput); err != nil {
					a.ai.renameError = err.Error()
					return
				}
				a.ai.sessionsDirty.Store(true)
				open = false
			})
		})
	})
	if !open {
		a.ai.renamingID, a.ai.renameRoot, a.ai.renameInput, a.ai.renameError = "", "", "", ""
	}
}

func (a *App) aiSessionListRow(c *ui.Context, p theme.Palette, item ai.SessionSummary, isCurrent bool) {
	isOtherWS := !sameWorkspaceDir(item.WorkspaceRoot, a.eng.RootDir())
	isRunning := a.ai.mgr.IsRunning(item.ID)
	hasAppr := a.ai.mgr.PendingApproval(item.ID) != nil
	hasQuestion := a.ai.mgr.PendingQuestion(item.ID) != nil

	actionClicked := false
	row := ui.Row(c.Key("ai-srow-"+item.ID)).FillWidth().Padding(6, 7).Gap(6).AlignItems(ui.Center).
		Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
	if isCurrent {
		row.Background(p.AIViolet.Alpha(0.14))
	} else if row.Hovered() {
		row.Background(p.Hover)
	}

	row.ContextMenu(func(m *ui.Menu) {
		if m.Item(a.tr("打开对话", "Open Conversation")).Chosen() {
			a.openSavedAISession(item)
		}
		pinLbl := a.tr("置顶对话", "Pin Conversation")
		if item.Pinned {
			pinLbl = a.tr("取消置顶", "Unpin Conversation")
		}
		if m.Item(pinLbl).Chosen() {
			_, _ = a.ai.mgr.TogglePinSession(item.WorkspaceRoot, item.ID)
			a.ai.sessionsDirty.Store(true)
		}
		if m.Item(a.tr("重命名", "Rename")).Chosen() {
			a.beginAIRename(item.WorkspaceRoot, item.ID, item.Title)
		}
		if m.Item(a.tr("从此分支 (Fork)", "Fork Conversation")).Chosen() {
			if forked, err := a.ai.mgr.ForkSession(item.WorkspaceRoot, item.ID); err == nil && forked != nil {
				a.selectAIConversation(forked.ID)
				a.ai.forkNext = forked.CLISessionID != ""
				a.ai.popover = ""
				a.ai.sessionsDirty.Store(true)
				a.notifyToast(a.tr("已创建对话分支", "Conversation Forked"), forked.Title, "info")
			}
		}
		if m.Item(a.tr("导出为 Markdown (复制到剪贴板)", "Export Markdown to Clipboard")).Chosen() {
			if rt := a.ai.mgr.GetRuntime(item.WorkspaceRoot, item.ID); rt != nil {
				if exportSnap, _, _, ok := a.ai.mgr.SnapshotSession(item.ID); ok {
					a.pendingClipboard = ai.ExportMarkdown(&exportSnap)
					a.statusMsg = a.tr("已将对话导出为 Markdown 到剪贴板", "Exported conversation Markdown to clipboard")
				}
			}
		}
		m.Separator()
		if m.Item(a.tr("删除对话", "Delete Conversation")).Chosen() {
			a.deleteAIConversation(item)
		}
	})

	row.Children(func() {
		if hasAppr || hasQuestion {
			lbl := a.tr("等待审批", "Approval needed")
			if !hasAppr && hasQuestion {
				lbl = a.tr("等待回答", "Input needed")
			}
			ui.Box(c.Key("ai-srow-warn-" + item.ID)).Width(7).Height(7).Radius(3.5).Background(p.Warning).Shrink(0).
				Label(lbl).Tooltip(lbl)
		} else if isRunning {
			loading.Arc(c, loading.Options{Size: 11, Color: p.AIViolet})
		} else if isCurrent {
			ui.Box(c).Width(6).Height(6).Radius(3).Background(p.AIViolet).Shrink(0)
		}

		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
				t := ui.Text(c, item.Title).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if isCurrent {
					t.Bold().TextColor(p.Text)
				} else {
					t.TextColor(p.Text)
				}
				if isOtherWS {
					ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.GroupBg).Children(func() {
						ui.Text(c, item.WorkspaceName).FontSize(9.5).TextColor(p.TextMuted).SingleLine()
					})
				}
			})
			meta := fmt.Sprintf("%s · %s · %d%s", formatRelativeTime(item.UpdatedAt), shortBackendLabel(item.BackendID, item.Model), item.TurnCount, a.tr("轮", " turns"))
			ui.Text(c, meta).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
		})

		if row.Hovered() {
			if wincIconBtn(c, p, "ai-srename-"+item.ID, theme.IconRename, 20, false, false, a.tr("重命名", "Rename")) {
				actionClicked = true
				a.beginAIRename(item.WorkspaceRoot, item.ID, item.Title)
			}
			pinCol := p.TextDim
			if item.Pinned {
				pinCol = p.AIViolet
			}
			pinBtn := ui.Row(c.Key("ai-spin-" + item.ID)).Width(20).Height(20).Center().Radius(4).Cursor(ui.CursorPointer)
			if pinBtn.Hovered() {
				pinBtn.Background(p.Selected)
			}
			pinBtn.Children(func() {
				ui.Text(c, "★").FontSize(10.5).TextColor(pinCol)
			})
			if pinBtn.Clicked() {
				actionClicked = true
				_, _ = a.ai.mgr.TogglePinSession(item.WorkspaceRoot, item.ID)
				a.ai.sessionsDirty.Store(true)
			}

			delBtn := ui.Row(c.Key("ai-sdel-" + item.ID)).Width(20).Height(20).Center().Radius(4).Cursor(ui.CursorPointer)
			if delBtn.Hovered() {
				delBtn.Background(p.Error.Alpha(0.16))
			}
			delBtn.Children(func() {
				theme.DrawIcon(c, theme.IconClose, 9.5, p.TextMuted)
			})
			if delBtn.Clicked() {
				actionClicked = true
				a.deleteAIConversation(item)
			}
		}
	})

	if row.Clicked() && !actionClicked {
		a.openSavedAISession(item)
	}
}

func (a *App) deleteAIConversation(item ai.SessionSummary) {
	prevDelEpoch := uint64(0)
	if a.ai.mgr != nil {
		prevDelEpoch = a.ai.mgr.SessionDeleteEpoch(item.ID)
	}
	if err := a.ai.mgr.DeleteSession(item.WorkspaceRoot, item.ID); err != nil {
		a.notifyToast(a.tr("无法删除对话", "Could not delete conversation"), err.Error(), "error")
		return
	}
	if hub := a.delegationHub(); hub != nil {
		hub.Delegations().MarkParentSessionDeletedForEpoch(item.ID, prevDelEpoch)
	}
	a.clearTurnRootSnapshot(item.ID, 0)
	delete(a.ai.drafts, item.ID)
	if a.ai.activeID == item.ID {
		a.ai.composerDoc = nil
		a.selectAIConversation("")
		a.ensureActiveAISession()
	}
	a.ai.sessionsDirty.Store(true)
}

// selectSavedAISessionDirect opens and selects a saved AI session directly in
// this window without forwarding or focusing another window (anti-recursion
// target for cross-window FocusWindowByIDWith callbacks).
func (a *App) selectSavedAISessionDirect(item ai.SessionSummary) {
	if a == nil || a.ai.mgr == nil {
		return
	}
	a.ai.show = true
	if a.ai.mgr.IsRunningTask(item.ID) {
		for _, run := range a.ai.schedules.running {
			if run.SessionID == item.ID {
				a.openPendingSchedule(run)
				return
			}
		}
		a.ai.popover = "schedules"
		a.showSchedulePage("running")
		a.refreshScheduleRunningNow()
		return
	}
	itemWS := rawWorkspacePath(item.WorkspaceRoot)
	if itemWS != "" {
		if info, err := os.Stat(itemWS); err != nil || !info.IsDir() {
			if rt := a.ai.mgr.GetRuntime(itemWS, item.ID); rt != nil && rt.Session != nil {
				a.ai.mgr.UpdateSession(item.ID, func(s *ai.Session) {
					s.WorkspaceRoot = itemWS
					s.BoundWorkdir = itemWS
				})
				a.selectAIConversation(item.ID)
				a.ai.forkNext = false
				a.ai.popover = ""
			}
			return
		}
	}
	if rt := a.ai.mgr.GetRuntime(itemWS, item.ID); rt != nil && rt.Session != nil {
		if a.eng != nil && itemWS != "" && !sameRawWorkspaceDir(itemWS, a.eng.RootDir()) && a.workspaceHasRoot(itemWS) {
			a.ai.mgr.UpdateSession(item.ID, func(s *ai.Session) {
				if isEmptyWorkspacePath(s.BoundWorkdir) {
					s.BoundWorkdir = safeCleanWorkspacePath(itemWS)
				}
			})
		}
		a.selectAIConversation(item.ID)
		a.ai.forkNext = false
		a.ai.popover = ""
	}
}

func (a *App) openSavedAISession(item ai.SessionSummary) {
	if a.ai.mgr.IsRunningTask(item.ID) {
		for _, run := range a.ai.schedules.running {
			if run.SessionID == item.ID {
				a.openPendingSchedule(run)
				return
			}
		}
		a.ai.popover = "schedules"
		a.showSchedulePage("running")
		a.refreshScheduleRunningNow()
		return
	}
	itemWS := rawWorkspacePath(item.WorkspaceRoot)
	if itemWS != "" {
		// 1. Multi-window ownership check: if another window owns this repo, focus the
		//    authoritative owner window directly via FocusWindowByIDWith + selectSavedAISessionDirect
		//    (preventing recursive forwarding on shared multi-root windows), or fall back
		//    strictly to read-only history preview (never writable here).
		if a.appHub().EffectiveReviewAccess(hubAccessRootKey(itemWS), a.windowID()) == ai.AccessReadOnlyPreview {
			ownerWinID := a.appHub().OwnerWindowForRoot(hubAccessRootKey(itemWS))
			if ownerWinID != "" && ownerWinID != a.windowID() && FocusWindowByIDWith(ownerWinID, a.windowID(), func(target *App) {
				target.selectSavedAISessionDirect(item)
			}) {
				a.ai.popover = ""
				a.statusMsg = a.tr("已切换到已打开的窗口: ", "Focused existing window: ") + filepath.Base(itemWS)
				return
			}
			if rt := a.ai.mgr.GetRuntime(itemWS, item.ID); rt != nil && rt.Session != nil {
				a.ai.mgr.UpdateSession(item.ID, func(s *ai.Session) {
					s.WorkspaceRoot = itemWS
					if isEmptyWorkspacePath(s.BoundWorkdir) {
						s.BoundWorkdir = itemWS
					}
				})
				a.selectAIConversation(item.ID)
				a.ai.forkNext = false
				a.ai.popover = ""
				msg := a.tr("该仓库已由其他窗口接管，当前仅以只读历史方式查看", "This repository is owned by another window; opened in read-only history mode.")
				a.statusMsg = msg
				a.notifyToast(a.tr("只读历史预览", "Read-Only History Preview"), msg, "info")
			}
			return
		}

		// 2. Missing workspace directory: never fall back to current workspace's writable engine!
		if info, err := os.Stat(itemWS); err != nil || !info.IsDir() {
			if rt := a.ai.mgr.GetRuntime(itemWS, item.ID); rt != nil && rt.Session != nil {
				a.ai.mgr.UpdateSession(item.ID, func(s *ai.Session) {
					s.WorkspaceRoot = itemWS
					s.BoundWorkdir = itemWS
				})
				a.selectAIConversation(item.ID)
				a.ai.forkNext = false
				a.ai.popover = ""
			}
			msg := a.tr("原工作区目录已不存在，仅以只读历史方式查看", "Original workspace directory no longer exists; viewing in read-only history mode.")
			a.statusMsg = msg
			a.notifyToast(a.tr("原工作区目录不存在", "Original Workspace Missing"), msg, "warning")
			return
		}

		// 3. Existing directory outside this window's attached roots: focus existing window or open new / switch safely.
		if a.eng != nil && !a.workspaceHasRoot(itemWS) {
			ownerWinID := a.appHub().OwnerWindowForRoot(itemWS)
			focused := false
			if ownerWinID != "" && ownerWinID != a.windowID() {
				focused = FocusWindowByIDWith(ownerWinID, a.windowID(), func(target *App) {
					target.selectSavedAISessionDirect(item)
				})
			} else if ownerWinID == "" {
				focused = FocusExistingWindowWith(itemWS, func(target *App) {
					if target != a {
						target.selectSavedAISessionDirect(item)
					}
				})
			}
			if focused {
				a.ai.popover = ""
				a.statusMsg = a.tr("已切换到已打开的窗口: ", "Focused existing window: ") + filepath.Base(itemWS)
				return
			}
			if a.ai.mgr != nil && a.ai.mgr.AnyRunning() {
				if a.onOpenNewWindow != nil {
					a.ai.popover = ""
					a.onOpenNewWindow(itemWS)
					a.notifyToast(
						a.tr("已在新窗口打开项目", "Opened Project in New Window"),
						a.tr("当前窗口有运行中的 AI 代理，已保留当前工作区并在新窗口打开目标项目。", "Active AI agents are running here; kept this workspace alive and opened the target project in a new window."),
						"info",
					)
					return
				}
				a.notifyToast(
					a.tr("当前有运行中的 AI 代理", "Active AI Agents Running"),
					a.tr("为避免中断正在执行的后台代理，已保留当前工作区，未切换到其他项目。", "Kept the current workspace alive instead of switching projects so running agents are not interrupted."),
					"warning",
				)
				a.statusMsg = a.tr("当前有运行中的 AI 代理，已保留当前工作区", "Running AI agents active; kept current workspace")
				return
			}
			if a.onOpenNewWindow != nil {
				a.ai.popover = ""
				a.onOpenNewWindow(itemWS)
				a.statusMsg = a.tr("已在新窗口打开项目: ", "Opened project in new window: ") + filepath.Base(itemWS)
				return
			}
			a.switchWorkspace(itemWS)
		}
	}
	if rt := a.ai.mgr.GetRuntime(itemWS, item.ID); rt != nil && rt.Session != nil {
		// If opened for an attached secondary multi-root directory, preserve BoundWorkdir so turns stay scoped there.
		if a.eng != nil && itemWS != "" && !sameRawWorkspaceDir(itemWS, a.eng.RootDir()) && a.workspaceHasRoot(itemWS) {
			a.ai.mgr.UpdateSession(item.ID, func(s *ai.Session) {
				if isEmptyWorkspacePath(s.BoundWorkdir) {
					s.BoundWorkdir = safeCleanWorkspacePath(itemWS)
				}
			})
		}
		a.selectAIConversation(item.ID)
		a.ai.forkNext = false
		a.ai.popover = ""
	}
}

func formatRelativeTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d小时前", int(d.Hours()))
	default:
		return t.Format("01-02")
	}
}

// aiBackendPopover renders a crisp, minimal backend/engine switcher under the
// top-right Backend pill (intentionally separated from Model/Effort/Permission).
func (a *App) aiBackendPopover(c *ui.Context, p theme.Palette, sess ai.Session) {
	ui.Box(c.Key("ai-backend-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-backend-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}

		ui.Column(c.Key("ai-backend-pop")).Absolute().Top(42).Right(8).Width(264).MaxHeight(340).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, 0.26)).Clip().Children(func() {
			ui.Scroll(c.Key("ai-backend-scroll")).Grow(1).FillWidth().MaxHeight(296).TrackScroll(&a.ai.backendScroll).Children(func() {
				ui.Column(c).FillWidth().Padding(6).Gap(2).Children(func() {
					// Unified Auto-Discovered Local Coding CLIs (Claude Code native + ACP CLIs: Antigravity, Codex, Cursor, OpenCode, etc.)
					ui.Text(c, a.tr("本机 CLI（自动发现）", "LOCAL CLI")).FontSize(9.5).Bold().TextColor(p.TextDim).Padding(2, 6, 1, 6)

					cliCount := 0
					if a.ai.mgr != nil {
						for _, b := range a.ai.mgr.Backends() {
							bk := b
							switch bk.Kind() {
							case ai.BackendClaudeCLI:
								if a.ai.claudeChecked && !a.ai.claudeStatus.Installed {
									continue
								}
								cliCount++
								a.aiBackendOptionRow(c, p, sess, bk.ID(), ai.BackendClaudeCLI,
									"Claude Code",
									a.defaultModelForBackend("claude_cli"),
									func() (string, ui.Color) {
										if a.ai.claudeChecking || a.ai.claudeModelsProbing {
											return a.tr("检测中", "…"), p.TextDim
										}
										if cb, ok := bk.(*ai.ClaudeCLIBackend); ok {
											if n := len(cb.AvailableModels()); n > 0 {
												return fmt.Sprintf(a.tr("原生 · %d", "Native · %d"), n), p.Success
											}
										}
										if a.ai.claudeStatus.Installed {
											return a.tr("原生", "Native"), p.Success
										}
										return a.tr("原生", "Native"), p.AIViolet
									},
								)
							case ai.BackendACP:
								cliCount++
								a.aiBackendOptionRow(c, p, sess, bk.ID(), ai.BackendACP,
									bk.Name(),
									a.defaultModelForBackend(bk.ID()),
									func() (string, ui.Color) {
										if a.ai.acpProbing[bk.ID()] {
											return a.tr("加载中", "…"), p.Accent
										}
										if acpB, ok := bk.(*ai.ACPBackend); ok {
											st := acpB.ProbeStatus()
											if st.Probed && st.Connected && st.ModelCount > 0 {
												return fmt.Sprintf("ACP · %d", st.ModelCount), p.Success
											}
											if st.Probed && !st.Connected {
												return a.tr("ACP · 异常", "ACP Err"), p.Warning
											}
										}
										return "ACP", p.Accent
									},
								)
							}
						}
					}
					if cliCount == 0 {
						ui.Row(c.Key("ai-bk-cli-empty")).FillWidth().Height(26).Padding(0, 8).Gap(6).AlignItems(ui.Center).
							Radius(theme.RadiusRow).Children(func() {
							ui.Text(c, a.tr("未检测到本机 CLI（安装 claude / agy / codex-acp 自动接入）", "No local CLIs detected")).
								FontSize(10.5).TextColor(p.TextDim).Grow(1).SingleLine().Ellipsis("…")
						})
					}

					ui.Text(c, a.tr("直连 API", "DIRECT API")).FontSize(9.5).Bold().TextColor(p.TextDim).Padding(5, 6, 1, 6)
					for _, pr := range a.cfg.AI.Presets {
						preset := pr
						a.aiBackendOptionRow(c, p, sess, preset.ID, ai.BackendOpenAICompat,
							preset.Name,
							preset.Model,
							func() (string, ui.Color) {
								if preset.KeyRef == "" {
									return a.tr("免密", "Local"), p.Success
								}
								if strings.HasPrefix(preset.KeyRef, "keychain:") {
									return "Keychain", p.Success
								}
								if strings.HasPrefix(preset.KeyRef, "$") {
									if os.Getenv(strings.TrimPrefix(preset.KeyRef, "$")) != "" {
										return "ENV", p.Success
									}
									return a.tr("未设 Key", "No Env"), p.Warning
								}
								return "Key", p.Success
							},
						)
					}
				})
			})

			ui.Row(c).FillWidth().Padding(5, 6).Gap(4).AlignItems(ui.Center).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				manageBtn := ui.Row(c.Key("ai-bk-manage")).Grow(1).Height(24).Padding(0, 6).Gap(6).
					AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
				if manageBtn.Hovered() {
					manageBtn.Background(p.Hover)
				}
				manageBtn.Children(func() {
					theme.DrawIcon(c, theme.IconGear, 11, p.Accent)
					ui.Text(c, a.tr("管理后端与 Key…", "Manage Backends…")).
						FontSize(11).TextColor(p.Accent).SingleLine()
				})
				if manageBtn.Clicked() {
					a.ai.popover = ""
					a.openSettings("mcp")
				}

				rescanLbl := a.tr("重新扫描", "Rescan")
				if a.ai.claudeChecking || a.ai.acpChecking {
					rescanLbl = a.tr("扫描中…", "Scanning…")
				}
				scanBtn := ui.Row(c.Key("ai-bk-scan-cli")).Height(24).Padding(0, 7).Center().
					Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
				if scanBtn.Hovered() {
					scanBtn.Background(p.Hover)
				}
				scanBtn.Children(func() {
					ui.Text(c, rescanLbl).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
				})
				if scanBtn.Clicked() {
					a.probeLocalCLIsAsync(true)
				}
			})
		})
	})
}

func (a *App) aiBackendOptionRow(
	c *ui.Context, p theme.Palette, sess ai.Session,
	id string, kind ai.BackendKind, title, model string,
	badgeFn func() (string, ui.Color),
) {
	selected := sess.BackendID == id
	row := ui.Row(c.Key("ai-bk-opt-"+id)).FillWidth().Height(28).Padding(0, 8).Gap(6).AlignItems(ui.Center).
		Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
	if selected {
		row.Background(p.AIViolet.Alpha(0.14))
	} else if row.Hovered() {
		row.Background(p.Hover)
	}
	row.Children(func() {
		t := ui.Text(c, title).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if selected {
			t.Bold().TextColor(p.AIViolet)
		} else {
			t.TextColor(p.Text)
		}
		badgeTxt, badgeCol := badgeFn()
		ui.Row(c).Height(16).Padding(0, 5).Center().Radius(4).Background(badgeCol.Alpha(0.14)).Shrink(0).Children(func() {
			ui.Text(c, badgeTxt).FontSize(9.5).Bold().TextColor(badgeCol).SingleLine()
		})
		if selected {
			theme.DrawIcon(c, theme.IconCheck, 10.5, p.AIViolet)
		}
	})
	if row.Clicked() {
		if a.ai.mgr == nil {
			return
		}
		if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(s *ai.Session) {
			if s.BackendID != id {
				s.CLISessionID = ""
			}
			s.BackendID = id
			s.BackendKind = kind
			s.Model = model
		}); err != nil {
			a.notifySessionUpdateError(err)
			return
		}
		a.reconcileRecoveredComposerForSession(sess.ID)
		a.cfg.AI.DefaultBackend = id
		a.persistSettings()
		a.ai.customModelInput = model
		a.ai.fetchModelsErr = ""
		a.ai.popover = ""
		if kind == ai.BackendACP {
			a.probeACPBackendModelsAsync(id, false)
		} else if kind == ai.BackendClaudeCLI {
			a.probeClaudeModelsAsync(false)
		}
	}
}

// aiSessionSettingsPopover renders the clean, unified composer settings popover
// (inspired by agent-desk / Cursor / Codex): Model, full Reasoning Effort chips
// (incl. xhigh / minimal / max), Fast Mode toggle, orthogonal Plan Mode, and Permission.
func (a *App) aiSessionSettingsPopover(c *ui.Context, p theme.Palette, sess ai.Session, caps ai.BackendCapabilities) {
	activePreset := a.activeAIPresetFor(sess.BackendID)
	var activeBackend ai.Backend
	var activeClaude *ai.ClaudeCLIBackend
	var activeACP *ai.ACPBackend
	if a.ai.mgr != nil {
		activeBackend = a.ai.mgr.Backend(sess.BackendID)
		if cb, ok := activeBackend.(*ai.ClaudeCLIBackend); ok {
			activeClaude = cb
			if len(cb.AvailableModels()) == 0 && !cb.Probed() {
				a.probeClaudeModelsAsync(false)
			}
		} else if ab, ok := activeBackend.(*ai.ACPBackend); ok {
			activeACP = ab
			if len(ab.AvailableModels()) == 0 && !ab.ProbeStatus().Probed {
				a.probeACPBackendModelsAsync(sess.BackendID, false)
			}
		}
	}
	models := ai.RecommendedModelsForBackend(activeBackend, activePreset, a.ai.fetchedModelsByID[sess.BackendID])
	efforts, fastTier := ai.EffortsForModel(models, sess.BackendKind, sess.Model)
	fastOn := ai.IsFastServiceTier(sess.ServiceTier)
	planOn := sess.Mode == ai.ModePlan

	ui.Box(c.Key("ai-settings-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-settings-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}

		ui.Column(c.Key("ai-settings-pop")).Absolute().Bottom(44).Left(8).Width(318).MaxHeight(520).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.97), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 12, 32, 0, ui.RGBA(0, 0, 0, 0.28)).Clip().Children(func() {
			ui.Scroll(c.Key("ai-settings-scroll")).Grow(1).FillWidth().MaxHeight(516).TrackScroll(&a.ai.settingsScroll).Children(func() {
				ui.Column(c).FillWidth().Padding(10).Gap(8).Children(func() {
					// 1. Model Picker (concise 1-line checkable list with exact model version IDs!)
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Row(c).FillWidth().Padding(0, 4, 2, 4).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Text(c, a.tr("模型", "Model")).FontSize(10.5).Bold().TextColor(p.TextDim).Grow(1)
							if activePreset != nil {
								refLbl := a.tr("刷新", "Refresh")
								if a.ai.fetchingModelsFor == activePreset.ID {
									refLbl = "…"
								}
								rb := ui.Row(c.Key("ai-model-refresh")).Height(18).Padding(0, 5).Center().Radius(4).Cursor(ui.CursorPointer)
								if rb.Hovered() {
									rb.Background(p.Hover)
								}
								rb.Children(func() { ui.Text(c, refLbl).FontSize(10).TextColor(p.Accent).SingleLine() })
								if rb.Clicked() {
									a.fetchModelsForActivePreset(*activePreset)
								}
							} else if activeClaude != nil {
								refLbl := a.tr("刷新", "Refresh")
								if a.ai.claudeModelsProbing {
									refLbl = a.tr("加载中…", "Loading…")
								}
								rb := ui.Row(c.Key("ai-claude-model-refresh")).Height(18).Padding(0, 5).Center().Radius(4).Cursor(ui.CursorPointer)
								if rb.Hovered() {
									rb.Background(p.Hover)
								}
								rb.Children(func() { ui.Text(c, refLbl).FontSize(10).TextColor(p.Accent).SingleLine() })
								if rb.Clicked() {
									a.probeClaudeModelsAsync(true)
								}
							} else if activeACP != nil {
								refLbl := a.tr("刷新", "Refresh")
								if a.ai.acpProbing[sess.BackendID] {
									refLbl = a.tr("加载中…", "Loading…")
								}
								rb := ui.Row(c.Key("ai-acp-model-refresh")).Height(18).Padding(0, 5).Center().Radius(4).Cursor(ui.CursorPointer)
								if rb.Hovered() {
									rb.Background(p.Hover)
								}
								rb.Children(func() { ui.Text(c, refLbl).FontSize(10).TextColor(p.Accent).SingleLine() })
								if rb.Clicked() {
									a.probeACPBackendModelsAsync(sess.BackendID, true)
								}
							}
							cb := ui.Row(c.Key("ai-custom-model-toggle")).Height(18).Padding(0, 5).Center().Radius(4).Cursor(ui.CursorPointer)
							if cb.Hovered() {
								cb.Background(p.Hover)
							}
							cb.Children(func() {
								ui.Text(c, a.tr("+ 自定义", "+ Custom")).FontSize(10).TextColor(p.TextMuted).SingleLine()
							})
							if cb.Clicked() {
								a.ai.customModelOpen = !a.ai.customModelOpen
								a.ai.customModelInput = sess.Model
							}
						})

						if a.ai.fetchModelsErr != "" {
							ui.Text(c, "⚠ "+a.ai.fetchModelsErr).FontSize(10).TextColor(p.Warning).Padding(0, 4).Wrap()
						}
						if activeClaude != nil {
							if a.ai.claudeModelsProbing && len(activeClaude.AvailableModels()) == 0 {
								ui.Row(c.Key("ai-claude-mdl-loading")).FillWidth().Padding(4, 6).Gap(6).AlignItems(ui.Center).Children(func() {
									loading.Arc(c, loading.Options{Size: 11, Color: p.AIViolet})
									ui.Text(c, a.tr("正在获取 Claude 模型具体版本…", "Fetching exact Claude model versions…")).
										FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
								})
							}
						}
						if activeACP != nil {
							if a.ai.acpProbing[sess.BackendID] && len(models) <= 1 {
								ui.Row(c.Key("ai-acp-mdl-loading")).FillWidth().Padding(4, 6).Gap(6).AlignItems(ui.Center).Children(func() {
									loading.Arc(c, loading.Options{Size: 11, Color: p.Accent})
									ui.Textf(c, a.tr("正在连接 %s 拉取模型列表…", "Connecting to %s for models…"), activeACP.Name()).
										FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
								})
							} else if st := activeACP.ProbeStatus(); st.Probed && !st.Connected && st.Error != "" {
								ui.Text(c, "⚠ "+st.Error).FontSize(10).TextColor(p.Warning).Padding(0, 4).Wrap()
							}
						}

						renderModelRows := func() {
							for _, opt := range models {
								mOpt := opt
								sel := strings.EqualFold(strings.TrimSpace(sess.Model), strings.TrimSpace(mOpt.ID))
								r := ui.Row(c.Key("ai-mdl-"+sess.BackendID+"-"+mOpt.ID)).FillWidth().Height(26).Padding(0, 8).Gap(6).
									AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
								if sel {
									r.Background(p.AIViolet.Alpha(0.13))
								} else if r.Hovered() {
									r.Background(p.Hover)
								}
								r.Children(func() {
									t := ui.Text(c, mOpt.Label).FontSize(12).SingleLine().Ellipsis("…")
									if sel {
										t.Bold().TextColor(p.Text)
									} else {
										t.TextColor(p.Text)
									}
									if mOpt.Badge != "" {
										ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).Background(p.GroupBg).Shrink(0).Children(func() {
											ui.Text(c, mOpt.Badge).FontSize(9).TextColor(p.TextMuted).SingleLine()
										})
									}
									ui.Box(c).Grow(1)
									if mOpt.ResolvedID != "" && !strings.EqualFold(mOpt.ResolvedID, mOpt.Label) {
										ui.Text(c, mOpt.ResolvedID).FontSize(9.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
									}
									if sel {
										theme.DrawIcon(c, theme.IconCheck, 11, p.AIViolet)
									}
								})
								if r.Clicked() {
									a.applyAIModelSelection(sess.ID, sess.BackendID, sess.BackendKind, mOpt.ID)
									a.ai.customModelInput = mOpt.ID
								}
							}
						}
						if len(models) > 7 {
							ui.Scroll(c.Key("ai-model-list-scroll")).FillWidth().MaxHeight(190).TrackScroll(&a.ai.modelListScroll).Children(func() {
								ui.Column(c).FillWidth().Gap(2).Children(renderModelRows)
							})
						} else {
							renderModelRows()
						}

						// On-demand Custom Model ID row (hidden until user clicks "+ 自定义")
						if a.ai.customModelOpen {
							ui.Row(c.Key("ai-custom-model-row")).FillWidth().Gap(5).AlignItems(ui.Center).Padding(4, 2, 0, 2).Children(func() {
								inp := ui.TextInput(c.Key("ai-custom-model-inp"), &a.ai.customModelInput).Grow(1).AutoFocus().
									Placeholder(a.tr("输入模型 ID (如 claude-opus-4-6)", "Model ID…"))
								applyModel := func() {
									a.applyAIModelSelection(sess.ID, sess.BackendID, sess.BackendKind, a.ai.customModelInput)
									a.ai.customModelOpen = false
								}
								if inp.Submitted() {
									applyModel()
								}
								if wincPillBtn(c, p, "ai-custom-model-apply", a.tr("应用", "Apply"), true) {
									applyModel()
								}
							})
						}
					})

					// 2. Reasoning Effort Pills (full set: default + minimal/low/medium/high/xhigh/max!)
					if len(efforts) > 0 {
						ui.Box(c).FillWidth().Height(1).Background(p.Border)
						ui.Column(c).FillWidth().Gap(5).Children(func() {
							ui.Text(c, a.tr("思考强度", "Reasoning Effort")).FontSize(10.5).Bold().TextColor(p.TextDim).Padding(0, 4)
							ui.Row(c).FillWidth().Wrap().Gap(4).Padding(0, 2).Children(func() {
								chip := func(val, label string) {
									active := strings.EqualFold(strings.TrimSpace(sess.Effort), val)
									eb := ui.Row(c.Key("ai-eff-"+val)).Height(22).Padding(0, 8).Center().
										Radius(5).Cursor(ui.CursorPointer)
									if active {
										eb.Background(p.AIViolet)
									} else if eb.Hovered() {
										eb.Background(p.Hover)
									} else {
										eb.Background(p.GroupBg)
									}
									eb.Children(func() {
										fg := p.Text
										if active {
											fg = p.OnAccent
										}
										t := ui.Text(c, label).FontSize(11).TextColor(fg).SingleLine()
										if active {
											t.Bold()
										}
									})
									if eb.Clicked() {
										if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(s *ai.Session) {
											s.Effort = val
										}); err != nil {
											a.notifySessionUpdateError(err)
										}
									}
								}
								chip("", a.tr("默认", "Default"))
								for _, ef := range efforts {
									chip(ef, ef)
								}
							})
						})
					}

					// 3. Fast Mode Toggle (ServiceTier: priority / fast — ready for Codex, OpenAI & Claude!)
					if caps.SupportsServiceTier && fastTier != "" {
						ui.Box(c).FillWidth().Height(1).Background(p.Border)
						fRow := ui.Row(c.Key("ai-set-fast-row")).FillWidth().Height(28).Padding(0, 8).Gap(6).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
						if fRow.Hovered() {
							fRow.Background(p.Hover)
						}
						fRow.Children(func() {
							ui.Text(c, "⚡").FontSize(11.5).TextColor(func() ui.Color {
								if fastOn {
									return p.Warning
								}
								return p.TextMuted
							}())
							ui.Text(c, a.tr("Fast 模式", "Fast Mode")).FontSize(12).TextColor(p.Text).Grow(1)
							stCol := p.TextDim
							stBg := p.GroupBg
							stLbl := a.tr("关", "Off")
							if fastOn {
								stCol = p.Warning
								stBg = p.Warning.Alpha(0.16)
								stLbl = a.tr("开", "On")
							}
							ui.Row(c).Height(18).Padding(0, 7).Center().Radius(9).Background(stBg).Children(func() {
								ui.Text(c, stLbl).FontSize(10).Bold().TextColor(stCol).SingleLine()
							})
						})
						if fRow.Clicked() {
							a.setAIFastMode(sess, !fastOn)
						}
					}

					// 4. Orthogonal Plan Mode Toggle (⇧Tab — combinable with any permission!)
					ui.Box(c).FillWidth().Height(1).Background(p.Border)
					pRow := ui.Row(c.Key("ai-set-plan-row")).FillWidth().Height(28).Padding(0, 8).Gap(6).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
					if pRow.Hovered() {
						pRow.Background(p.Hover)
					}
					pRow.Children(func() {
						ui.Text(c, a.tr("Plan 模式", "Plan Mode")).FontSize(12).TextColor(p.Text)
						ui.Text(c, a.tr("只读规划 · ⇧Tab", "Read-only · ⇧Tab")).FontSize(10).TextColor(p.TextDim).Grow(1)
						stCol := p.TextDim
						stBg := p.GroupBg
						stLbl := a.tr("关", "Off")
						if planOn {
							stCol = p.Accent
							stBg = p.Accent.Alpha(0.16)
							stLbl = a.tr("开", "On")
						}
						ui.Row(c).Height(18).Padding(0, 7).Center().Radius(9).Background(stBg).Children(func() {
							ui.Text(c, stLbl).FontSize(10).Bold().TextColor(stCol).SingleLine()
						})
					})
					if pRow.Clicked() {
						a.toggleAIPlanMode(sess)
					}

					// 5. Permission Policy (clean 1-line checkable list!)
					ui.Box(c).FillWidth().Height(1).Background(p.Border)
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Text(c, a.tr("权限策略", "Permission")).FontSize(10.5).Bold().TextColor(p.TextDim).Padding(0, 4, 2, 4)
						if a.isSessionContractReadOnly(sess) {
							ui.Text(c, a.tr("只读目标已锁定，不可切换为可写模式，请新建可写任务", "Read-only target locked; start a new writable task for edits.")).
								FontSize(10).TextColor(p.TextDim).Padding(0, 4, 3, 4).Wrap()
						}

						effApproval := a.effectiveSessionApproval(sess)
						permRow := func(pol ai.ApprovalPolicy, col ui.Color, label, flagTag string) {
							active := effApproval == pol
							r := ui.Row(c.Key("ai-pol-"+string(pol))).FillWidth().Height(26).Padding(0, 8).Gap(6).
								AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
							if active {
								r.Background(col.Alpha(0.13))
							} else if r.Hovered() {
								r.Background(p.Hover)
							}
							r.Children(func() {
								ui.Box(c).Width(5.5).Height(5.5).Radius(3).Background(col).Shrink(0)
								t := ui.Text(c, label).FontSize(12).Grow(1).SingleLine()
								if active {
									t.Bold().TextColor(col)
								} else {
									t.TextColor(p.Text)
								}
								ui.Text(c, flagTag).FontSize(9.5).TextColor(p.TextDim).SingleLine()
								if active {
									theme.DrawIcon(c, theme.IconCheck, 10.5, col)
								}
							})
							if r.Clicked() {
								a.applyAIPermissionPolicy(sess.ID, pol)
								a.ai.popover = ""
							}
						}

						permRow(ai.ApprovalReview, p.AIViolet, a.tr("缓冲审阅（推荐）", "Buffer Review"), "acceptEdits")
						permRow(ai.ApprovalAuto, p.Accent, a.tr("自动放行", "Auto-Approve"), "auto")
						permRow(ai.ApprovalBypass, p.Warning, a.tr("跳过确认 (YOLO)", "Bypass"), "bypassPermissions")
						permRow(ai.ApprovalReadOnly, p.TextMuted, a.tr("不询问（仅安全）", "Don't Ask"), "dontAsk")
					})

					// 6. Chat Font Size (accessible at all sidebar widths including narrow 300px)
					ui.Box(c).FillWidth().Height(1).Background(p.Border)
					chatFS := a.aiChatFontSize()
					ui.Row(c.Key("ai-set-font-size-row")).FillWidth().Height(28).Padding(0, 8).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, a.tr("对话字号", "Chat Font Size")).FontSize(12).TextColor(p.Text).Grow(1)
						if wincPillBtn(c, p, "ai-pop-fs-dec", "A−", false) && chatFS > config.MinAIChatFontSize {
							a.setAIChatFontSize(chatFS - 1)
						}
						ui.Textf(c, "%.1f", chatFS).FontSize(11).Bold().TextColor(p.Text).SingleLine()
						if wincPillBtn(c, p, "ai-pop-fs-inc", "A+", false) && chatFS < config.MaxAIChatFontSize {
							a.setAIChatFontSize(chatFS + 1)
						}
						if chatFS != config.DefaultAIChatFontSize {
							if wincPillBtn(c, p, "ai-pop-fs-reset", a.tr("重置", "Reset"), false) {
								a.setAIChatFontSize(config.DefaultAIChatFontSize)
							}
						}
					})
				})
			})
		})
	})
}

func (a *App) aiSlashPopover(c *ui.Context, p theme.Palette, sess ai.Session) {
	allCmds := a.refreshAISlashCommands(a.aiEffectiveScope(sess))
	q := ""
	if strings.HasPrefix(a.ai.input, "/") {
		q = strings.TrimPrefix(strings.TrimSpace(a.ai.input), "/")
	}
	filtered := ai.FilterSlashCommands(allCmds, q)
	if a.ai.slashIdx >= len(filtered) || a.ai.slashIdx < 0 {
		a.ai.slashIdx = 0
	}

	ui.Box(c.Key("ai-slash-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-slash-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
			a.ai.dismissedInlinePop = a.ai.input
		}

		ui.Column(c.Key("ai-slash-pop")).Absolute().Bottom(118).Left(8).Right(8).MaxHeight(360).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, 0.28)).Clip().Children(func() {
			ui.Row(c).FillWidth().Padding(7, 10).Gap(6).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, a.tr("斜杠命令 (/)", "Slash Commands (/)")).FontSize(11).Bold().TextColor(p.Text).Grow(1)
				ui.Text(c, a.tr("↑↓ 选择 · Tab 补全 · Enter 执行", "↑↓ Nav · Tab Complete · Enter Run")).FontSize(9.5).TextColor(p.TextDim)
			})

			ui.Scroll(c.Key("ai-slash-scroll")).Grow(1).FillWidth().MaxHeight(316).TrackScroll(&a.ai.slashScroll).Children(func() {
				ui.Column(c).FillWidth().Padding(5, 6).Gap(2).Children(func() {
					if len(filtered) == 0 {
						ui.Box(c).FillWidth().Padding(14, 8).Center().Children(func() {
							ui.Text(c, a.tr("无匹配命令（Claude CLI 可直接发送自定义 /命令）", "No matching command")).
								FontSize(11).TextColor(p.TextDim)
						})
						return
					}
					for i, cmd := range filtered {
						idx := i
						item := cmd
						if item.Name == "mcp" {
							item.ArgsHint, item.Description = a.mcpSlashCommandHints(sess)
						}
						sel := idx == a.ai.slashIdx
						row := ui.Row(c.Key("ai-sl-"+item.Source+"-"+item.Name)).FillWidth().Padding(5, 8).Gap(6).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
						if sel {
							row.Background(p.AIViolet.Alpha(0.15))
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
								ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
									t := ui.Text(c, "/"+item.Name).FontSize(11.5).SingleLine()
									if sel {
										t.Bold().TextColor(p.AIViolet)
									} else {
										t.Bold().TextColor(p.Text)
									}
									if item.ArgsHint != "" {
										ui.Text(c, item.ArgsHint).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
									}
								})
								ui.Text(c, item.Description).FontSize(10).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
							})
							catCol := p.TextDim
							if item.Source == "skill" || item.Source == "claude_cmd" {
								catCol = p.Accent
							} else if item.Source == "cli" {
								catCol = p.AIViolet
							}
							ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(catCol.Alpha(0.12)).Children(func() {
								ui.Text(c, item.Category).FontSize(9).TextColor(catCol).SingleLine()
							})
						})
						if row.Clicked() {
							a.activateSlashCommandItem(sess, item)
						}
					}
				})
			})
		})
	})
}

func (a *App) activateSlashCommandItem(sess ai.Session, item ai.SlashCommand) {
	hasPending := a.ai.mgr != nil && (a.ai.mgr.PendingApproval(sess.ID) != nil || a.ai.mgr.PendingQuestion(sess.ID) != nil)
	if hasPending && item.Name != "mcp" {
		a.ai.popover = ""
		a.statusMsg = a.tr("请先处理 AI 面板中待确认的操作或问题", "Resolve pending AI approval or question first")
		return
	}
	if item.Name == "mcp" {
		a.clearComposerTextProgrammatic(ComposerEditProgram)
		a.ai.popover = ""
		var rtSess *ai.Session
		if a.ai.mgr != nil {
			if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil {
				rtSess = rt.Session
			}
		}
		a.handleMCPSlashCommand(rtSess, sess, "")
		return
	}
	// Instant IDE / mode / quick-task commands run directly when clicked!
	if item.Source == "builtin" {
		if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
			a.tryHandleSlashSubmit(rt.Session, item.Name, "")
			return
		}
	}
	// Custom .claude/commands, skills, or CLI commands populate `/name ` cleanly so user can add args or press ⌘↵!
	a.setComposerTextProgrammatic("/"+item.Name+" ", ComposerEditProgram)
	a.ai.popover = ""
}

func (a *App) aiAtContextPopover(c *ui.Context, p theme.Palette) {
	ui.Box(c.Key("ai-at-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-at-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}

		ui.Column(c.Key("ai-at-pop")).Absolute().Bottom(124).Left(8).Right(8).MaxHeight(300).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, 0.28)).Padding(8).Gap(5).Children(func() {
			atSearch := ui.TextInput(c.Key("ai-at-search"), &a.ai.atQuery).FillWidth().
				Placeholder(a.tr("搜索文件或选择 IDE 上下文…", "Filter files or pick IDE context…"))
			if !a.ai.atFromTyping {
				atSearch.AutoFocus()
			}

			ui.Scroll(c.Key("ai-at-scroll")).Grow(1).FillWidth().MaxHeight(230).TrackScroll(&a.ai.atScroll).Children(func() {
				ui.Column(c).FillWidth().Gap(2).Children(func() {
					addItem := func(key string, ic theme.IconSpec, col ui.Color, title, sub string, fn func()) {
						r := ui.Row(c.Key("ai-at-"+key)).FillWidth().Height(26).Padding(0, 7).Gap(6).
							AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
						if r.Hovered() {
							r.Background(p.Hover)
						}
						r.Children(func() {
							theme.DrawIcon(c, ic, 11.5, col)
							ui.Text(c, title).FontSize(11.5).TextColor(p.Text).Shrink(0)
							ui.Text(c, sub).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						})
						if r.Clicked() {
							fn()
							if a.ai.atFromTyping {
								a.stripTrailingAtTokenFromComposer()
								a.ai.atFromTyping = false
							}
							a.ai.popover = ""
						}
					}

					q := strings.ToLower(strings.TrimSpace(a.ai.atQuery))
					if q == "" {
						if dbgAtt := a.buildDebugContextAttachment(); dbgAtt != nil {
							addItem("dbg", theme.IconDebug, p.Accent, a.tr("当前调试状态", "Paused Debug State"), dbgAtt.Label, func() {
								a.addAIAttachment(*dbgAtt)
							})
						}
						if failAtt := a.buildFailingTestsAttachment(); failAtt != nil {
							addItem("tests", theme.IconTest, p.Error, a.tr("失败测试用例", "Failing Tests"), failAtt.Label, func() {
								a.addAIAttachment(*failAtt)
							})
						}
						if diagAtt := a.buildDiagnosticsAttachment(); diagAtt != nil {
							addItem("diags", theme.IconAlert, p.Warning, a.tr("LSP 编译诊断", "LSP Diagnostics"), diagAtt.Label, func() {
								a.addAIAttachment(*diagAtt)
							})
						}
						if gitAtt := a.buildGitDiffAttachment(); gitAtt != nil {
							addItem("git", theme.IconGit, p.GitMod, a.tr("Git 未提交变更", "Git Status / Diff"), gitAtt.Label, func() {
								a.addAIAttachment(*gitAtt)
							})
						}
						if tab := a.currentTab(); tab != nil && tab.doc != nil {
							rel := tab.doc.RelPath
							addItem("cur-file", theme.IconFile, p.AIViolet, a.tr("当前文件", "Current File"), rel, func() {
								a.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: rel, Path: rel})
							})
						}
						addItem("clip-img", theme.IconPhoto, p.Accent, a.tr("粘贴剪贴板截图", "Paste Clipboard Screenshot"), a.tr("PNG / JPG / WebP", "PNG / JPG / WebP"), func() {
							if !a.pasteAIContent(c.Services(), "") {
								a.statusMsg = a.tr("剪贴板中未检测到图片", "No image found in clipboard")
							}
						})
					}

					shown := 0
					for _, f := range a.files {
						if q != "" && !strings.Contains(strings.ToLower(f.RelPath), q) {
							continue
						}
						rel := f.RelPath
						abs := f.AbsPath
						if ai.IsSupportedImagePath(rel) {
							addItem("f-"+rel, theme.IconPhoto, p.Accent, filepath.Base(rel), rel, func() {
								a.attachAIImageFile(abs)
							})
						} else {
							addItem("f-"+rel, theme.IconFile, p.TextMuted, "@"+filepath.Base(rel), rel, func() {
								a.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: rel, Path: rel})
							})
						}
						shown++
						if shown >= 12 {
							break
						}
					}
				})
			})
		})
	})
}

func (a *App) aiEffectiveScope(sess ai.Session) string {
	if sess.FollowActiveFile && a.eng != nil && a.eng.IsMultiRoot() {
		return a.projectName(a.activeProjectRoot())
	}
	return sess.ScopeRoot
}

func (a *App) aiScopeLabel(sess ai.Session) string {
	scope := a.aiEffectiveScope(sess)
	if scope == "" {
		scope = a.tr("全部项目", "All projects")
	} else if sess.FollowActiveFile {
		return a.tr("跟随文件 · ", "Follow file · ") + scope
	}
	return a.tr("AI 范围 · ", "AI scope · ") + scope
}

func (a *App) aiScopePopover(c *ui.Context, p theme.Palette, sess ai.Session) {
	ui.Box(c.Key("ai-scope-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-scope-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}
		ui.Column(c.Key("ai-scope-pop")).Absolute().Bottom(42).Left(8).Width(258).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 8, 22, 0, ui.RGBA(0, 0, 0, 0.24)).Padding(6).Gap(2).Children(func() {
			ui.Text(c, a.tr("AI 对话范围", "AI conversation scope")).FontSize(11).Bold().TextColor(p.Text).Padding(2, 6)
			opt := func(alias, label string, follow bool) {
				active := sess.FollowActiveFile == follow && (follow || sess.ScopeRoot == alias)
				r := ui.Row(c.Key(fmt.Sprintf("ai-sc-%t-%s", follow, alias))).FillWidth().Height(26).Padding(0, 8).Gap(6).
					AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
				if follow {
					r.Label(a.tr("AI 跟随当前文件", "AI follows current file"))
				}
				if active {
					r.Background(p.AIViolet.Alpha(0.14))
				} else if r.Hovered() {
					r.Background(p.Hover)
				}
				r.Children(func() {
					theme.DrawIcon(c, theme.IconFolder, 11, p.TextMuted)
					ui.Text(c, label).FontSize(11).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(label)
					if active {
						theme.DrawIcon(c, theme.IconCheck, 10.5, p.AIViolet)
					}
				})
				if r.Clicked() {
					if err := a.ai.mgr.UpdateSessionErr(sess.ID, func(s *ai.Session) {
						s.ScopeRoot = alias
						s.FollowActiveFile = follow
					}); err != nil {
						a.notifySessionUpdateError(err)
						return
					}
					a.reconcileRecoveredComposerForSession(sess.ID)
					a.ai.popover = ""
				}
			}
			opt("", a.tr("全部项目", "All projects"), false)
			opt("", a.tr("跟随当前文件 · ", "Follow current file · ")+a.projectName(a.activeProjectRoot()), true)
			ui.Scroll(c.Key("ai-scope-projects")).FillWidth().MaxHeight(156).Children(func() {
				ui.Column(c).FillWidth().Children(func() {
					for _, rt := range a.eng.WorkspaceRoots() {
						opt(rt.Name, rt.Name, false)
					}
				})
			})
			ui.Text(c, a.tr("下轮对话优先参考所选项目。命令权限单独确认。", "Prioritize this project on the next turn. Command permissions are separate.")).
				FillWidth().Wrap().FontSize(10.5).TextColor(p.TextMuted).Padding(4, 6)
		})
	})
}

func (a *App) aiContextPopover(c *ui.Context, p theme.Palette, sess ai.Session, running, hasPending bool) {
	used, winSize, pct, estimated := a.aiSessionContextStats(sess)
	remain := winSize - used
	if remain < 0 {
		remain = 0
	}
	barCol := p.AIViolet
	if pct >= 90 {
		barCol = p.Error
	} else if pct >= 75 {
		barCol = p.Warning
	}

	ui.Box(c.Key("ai-ctx-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-ctx-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}
		ui.Column(c.Key("ai-ctx-pop")).Absolute().Bottom(42).Right(8).Width(296).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 8, 22, 0, ui.RGBA(0, 0, 0, 0.24)).Padding(10).Gap(8).Children(func() {
			// Header: title + percentage badge
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Text(c, a.tr("上下文窗口", "Context Window")).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).SingleLine()
				pctText := fmt.Sprintf("%d%%", pct)
				if estimated {
					pctText = fmt.Sprintf("~%d%%", pct)
				}
				ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(barCol.Alpha(0.15)).Shrink(0).Children(func() {
					ui.Text(c, pctText).FontSize(10.5).Bold().TextColor(barCol).SingleLine()
				})
			})

			// Progress bar (full width)
			const popBarW float32 = 274
			fillW := popBarW * float32(pct) / 100.0
			if pct > 0 && fillW < 4 {
				fillW = 4
			}
			ui.Box(c).FillWidth().Height(6).Radius(3).Background(p.Border).Clip().Children(func() {
				if fillW > 0 {
					ui.Box(c).Width(fillW).Height(6).Radius(3).Background(barCol)
				}
			})

			// Token usage & remaining breakdown
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				usedStr := formatCompactTokens(used)
				if estimated {
					usedStr = "~" + usedStr
				}
				ui.Textf(c, a.tr("已用 %s / %s", "Used %s / %s"), usedStr, formatCompactTokens(winSize)).
					FontSize(10.5).TextColor(p.Text).Grow(1).SingleLine()
				ui.Textf(c, a.tr("剩余 %s", "%s left"), formatCompactTokens(remain)).
					FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
			})

			if estimated {
				ui.Text(c, a.tr("用量按消息估算，收到后端统计后校正。",
					"Usage is estimated from messages until the backend reports it.")).
					FontSize(9.5).TextColor(p.TextDim).Wrap()
			}
			if sess.ContextWindow <= 0 || sess.WindowEstimated {
				ui.Text(c, a.tr("容量按模型估算，收到后端上报后校正。", "Estimated capacity until the backend reports it.")).FontSize(10).TextColor(p.TextDim).Wrap()
			}
			if sess.BackendKind == ai.BackendClaudeCLI {
				a.claudeCompactPicker(c, p, sess, winSize)
			}
			if sess.InputTokens+sess.OutputTokens > 0 || sess.CostUSD > 0 {
				meta := fmt.Sprintf(a.tr("本会话累计：输入 %s · 输出 %s", "Session total: in %s · out %s"),
					formatCompactTokens(sess.InputTokens), formatCompactTokens(sess.OutputTokens))
				if sess.CostUSD > 0 {
					meta += fmt.Sprintf(" · $%.3f", sess.CostUSD)
				}
				ui.Text(c, meta).FontSize(9.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
			}

			ui.Box(c).FillWidth().Height(1).Background(p.Border)

			// Active & Auto-Injected Context section
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, a.tr("当前携带上下文", "INCLUDED CONTEXT")).FontSize(9.5).Bold().TextColor(p.TextDim)

				// 1. Active editor file (auto-injected)
				activeFile := ""
				if tab := a.currentTab(); tab != nil && tab.doc != nil {
					activeFile = tab.doc.RelPath
				}
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					theme.DrawIcon(c, theme.IconFile, 11, p.TextMuted)
					if activeFile != "" {
						ui.Text(c, activeFile).FontSize(10.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Accent.Alpha(0.14)).Shrink(0).Children(func() {
							ui.Text(c, a.tr("当前文件", "Active")).FontSize(9).TextColor(p.Accent).SingleLine()
						})
					} else {
						ui.Text(c, a.tr("无活动编辑文件", "No active editor file")).FontSize(10.5).TextColor(p.TextDim).Grow(1).SingleLine()
					}
				})

				// 2. Auto-loaded project rules (AGENTS.md / CLAUDE.md)
				rules := a.projectRuleFiles(a.aiEffectiveScope(sess))
				if len(rules) > 0 {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						theme.DrawIcon(c, theme.IconInfo, 11, p.TextMuted)
						ui.Text(c, strings.Join(rules, ", ")).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(strings.Join(rules, "\n"))
						ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Success.Alpha(0.14)).Shrink(0).Children(func() {
							ui.Text(c, a.tr("项目规则", "Rules")).FontSize(9).TextColor(p.Success).SingleLine()
						})
					})
				}

				var skills []string
				for _, cmd := range a.refreshAISlashCommands(a.aiEffectiveScope(sess)) {
					if cmd.Source == "skill" {
						skills = append(skills, "/"+cmd.Name)
					}
				}
				if len(skills) > 0 {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						theme.DrawIcon(c, theme.IconAI, 11, p.AIViolet)
						ui.Text(c, strings.Join(skills, "  ")).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(strings.Join(skills, "\n"))
						ui.Textf(c, a.tr("%d 个技能", "%d skills"), len(skills)).FontSize(10).TextColor(p.AIViolet).Shrink(0)
					})
				}

				// 3. Pending @ attachments
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "@").FontSize(10.5).Bold().TextColor(p.AIViolet).Shrink(0)
					if len(a.ai.attachments) > 0 {
						names := make([]string, 0, len(a.ai.attachments))
						for _, att := range a.ai.attachments {
							names = append(names, att.Label)
						}
						ui.Textf(c, a.tr("已附加 %d 项：%s", "%d attached: %s"), len(a.ai.attachments), strings.Join(names, ", ")).
							FontSize(10.5).TextColor(p.AIViolet).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					} else {
						ui.Text(c, a.tr("未手动附加 @ 上下文", "No @ attachments")).FontSize(10.5).TextColor(p.TextDim).Grow(1).SingleLine()
					}
					addBtn := ui.Row(c.Key("ai-ctx-add-at")).Height(18).Padding(0, 6).Center().Radius(4).
						Background(p.AIViolet.Alpha(0.14)).Shrink(0).Cursor(ui.CursorPointer)
					if addBtn.Hovered() {
						addBtn.Background(p.AIViolet.Alpha(0.25))
					}
					addBtn.Children(func() {
						ui.Text(c, a.tr("+ 添加", "+ Add")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
					})
					if addBtn.Clicked() {
						a.ai.popover = "at"
						a.ai.atQuery = ""
						a.ai.atFromTyping = false
					}
				})
			})

			ui.Box(c).FillWidth().Height(1).Background(p.Border)

			// Footer actions: /compact + New Chat
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				canCompact := !running && !hasPending && len(sess.Messages) > 0
				cmpBtn := ui.Row(c.Key("ai-ctx-pop-compact")).Grow(1).Height(24).Padding(0, 8).Center().Radius(5)
				if canCompact {
					cmpBtn.Cursor(ui.CursorPointer).Background(p.AIViolet.Alpha(0.15))
					if cmpBtn.Hovered() {
						cmpBtn.Background(p.AIViolet.Alpha(0.26))
					}
				} else {
					cmpBtn.Background(p.Hover.Alpha(0.5))
				}
				cmpBtn.Children(func() {
					col := p.TextDim
					if canCompact {
						col = p.AIViolet
					}
					ui.Text(c, a.tr("压缩上下文 (/compact)", "Compact (/compact)")).FontSize(10.5).Bold().TextColor(col).SingleLine()
				})
				if canCompact && cmpBtn.Clicked() {
					a.ai.popover = ""
					if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
						a.tryHandleSlashSubmit(rt.Session, "compact", "")
					}
				}

				newBtn := ui.Row(c.Key("ai-ctx-pop-new")).Height(24).Padding(0, 8).Center().Radius(5).
					Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Shrink(0).Cursor(ui.CursorPointer)
				if newBtn.Hovered() {
					newBtn.Background(p.Hover)
				}
				newBtn.Children(func() {
					ui.Text(c, a.tr("新对话", "New")).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
				})
				if newBtn.Clicked() {
					a.ai.popover = ""
					a.newAIDraftSession()
				}
			})
		})
	})
}

// aiImportHistoryModal lets users import local Claude Code (~/.claude/projects)
// and Codex (~/.codex/sessions) conversation histories scoped by current project
// or grouped across all local projects.
func (a *App) aiImportHistoryModal(c *ui.Context, p theme.Palette) {
	if !a.ai.importOpen {
		return
	}

	var curProjectItems, allFiltered []ai.ExternalSession
	q := strings.ToLower(strings.TrimSpace(a.ai.importQuery))
	unimportedCur := 0
	for _, it := range a.ai.importItems {
		if a.ai.importSource != "" && it.Source != a.ai.importSource {
			continue
		}
		if q != "" {
			hay := strings.ToLower(it.Title + " " + it.PreviewText + " " + it.WorkspaceName + " " + it.WorkspaceRoot + " " + it.Model)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		allFiltered = append(allFiltered, it)
		if it.MatchesCurrentProject {
			curProjectItems = append(curProjectItems, it)
			if !it.AlreadyImported {
				unimportedCur++
			}
		}
	}

	wincFloatingCard(c, p, &a.ai.importOpen, 650, func() {
		ui.Column(c.Key("ai-import-modal")).FillWidth().MaxHeight(560).Children(func() {
			// Header
			ui.Row(c).FillWidth().Height(40).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 14, p.AIViolet)
				ui.Text(c, a.tr("按项目导入本机历史对话", "Import Local Conversation History")).
					FontSize(13).Bold().TextColor(p.Text).Grow(1)
				scanLbl := a.tr("重新扫描", "Rescan")
				if a.ai.importLoading {
					scanLbl = a.tr("扫描中…", "Scanning…")
				}
				if wincPillBtn(c, p, "ai-imp-rescan", scanLbl, false) {
					a.refreshAIImportHistoryAsync()
				}
				if wincIconBtn(c, p, "ai-imp-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.ai.importOpen = false
				}
			})

			// Filter & Scope Toolbar
			ui.Column(c).FillWidth().Padding(10, 14, 8, 14).Gap(8).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					scopeTab := func(idx int, label string) {
						active := a.ai.importScope == idx
						b := ui.Row(c.Key(fmt.Sprintf("ai-imp-scope-%d", idx))).Height(24).Padding(0, 9).Center().
							Radius(5).Cursor(ui.CursorPointer)
						if active {
							b.Background(p.AIViolet.Alpha(0.16))
						} else if b.Hovered() {
							b.Background(p.Hover)
						}
						b.Children(func() {
							t := ui.Text(c, label).FontSize(11.5).SingleLine()
							if active {
								t.Bold().TextColor(p.AIViolet)
							} else {
								t.TextColor(p.TextMuted)
							}
						})
						if b.Clicked() {
							a.ai.importScope = idx
						}
					}
					scopeTab(0, fmt.Sprintf(a.tr("当前项目 (%d)", "Current Project (%d)"), len(curProjectItems)))
					scopeTab(1, fmt.Sprintf(a.tr("全部项目 · 按项目分组 (%d)", "All Projects (%d)"), len(allFiltered)))

					ui.Box(c).Grow(1)

					// Source filter chips: 全部 / Claude / Codex
					srcChip := func(src, label string) {
						active := a.ai.importSource == src
						b := ui.Row(c.Key("ai-imp-src-"+src)).Height(22).Padding(0, 8).Center().
							Radius(5).Cursor(ui.CursorPointer)
						if active {
							b.Background(p.Selected)
						} else if b.Hovered() {
							b.Background(p.Hover)
						}
						b.Children(func() {
							t := ui.Text(c, label).FontSize(10.5).SingleLine()
							if active {
								t.Bold().TextColor(p.Text)
							} else {
								t.TextColor(p.TextMuted)
							}
						})
						if b.Clicked() {
							a.ai.importSource = src
						}
					}
					srcChip("", a.tr("全部", "All"))
					srcChip(ai.ExternalSourceClaude, "Claude")
					srcChip(ai.ExternalSourceCodex, "Codex")
				})

				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.TextInput(c.Key("ai-imp-search"), &a.ai.importQuery).Grow(1).AutoFocus().
						Placeholder(a.tr("搜索历史对话标题、项目名或路径…", "Search title, project name, or path…"))
					if a.ai.importScope == 0 && unimportedCur > 0 && a.eng != nil {
						if wincPillBtn(c, p, "ai-imp-batch-cur",
							fmt.Sprintf(a.tr("一键导入当前项目 (%d)", "Import All Current (%d)"), unimportedCur),
							true) {
							var toImport []ai.ExternalSession
							for _, it := range curProjectItems {
								if !it.AlreadyImported {
									toImport = append(toImport, it)
								}
							}
							a.importBatchExternalSessions(toImport, a.eng.RootDir())
						}
					}
				})
			})

			// Scrollable Results Body
			ui.Scroll(c.Key("ai-imp-scroll")).Grow(1).FillWidth().MaxHeight(390).TrackScroll(&a.ai.importScroll).Children(func() {
				ui.Column(c).FillWidth().Padding(10, 14).Gap(6).Children(func() {
					if a.ai.importLoading {
						ui.Row(c).FillWidth().Padding(28, 0).Center().Gap(8).Children(func() {
							loading.Arc(c, loading.Options{Size: 14, Color: p.AIViolet})
							ui.Text(c, a.tr("正在扫描 ~/.claude/projects 与 ~/.codex/sessions…", "Scanning ~/.claude/projects and ~/.codex/sessions…")).
								FontSize(12).TextColor(p.TextMuted)
						})
						return
					}

					if a.ai.importScope == 0 {
						if len(curProjectItems) == 0 {
							ui.Column(c).FillWidth().Padding(24, 12).Center().Gap(6).Children(func() {
								ui.Text(c, a.tr("当前项目暂未找到 Claude / Codex 历史对话", "No Claude / Codex history matched this project")).
									FontSize(12.5).Bold().TextColor(p.TextMuted)
								ui.Text(c, a.tr("可切换到「全部项目」查看本机其他项目的历史记录并按项目导入。", "Switch to All Projects to browse and import from other directories.")).
									FontSize(11).TextColor(p.TextDim)
							})
							return
						}
						for _, it := range curProjectItems {
							a.aiImportHistoryRow(c, p, it, false)
						}
						return
					}

					// Scope 1: Grouped by Project!
					groups := ai.GroupExternalSessionsByProject(allFiltered)
					if len(groups) == 0 {
						ui.Column(c).FillWidth().Padding(24, 12).Center().Gap(6).Children(func() {
							ui.Text(c, a.tr("未发现本机历史对话", "No local history conversations found")).
								FontSize(12.5).Bold().TextColor(p.TextMuted)
							ui.Text(c, a.tr("支持自动读取 ~/.claude/projects/*/*.jsonl 与 ~/.codex/sessions/*/*.jsonl。", "Reads ~/.claude/projects/*/*.jsonl and ~/.codex/sessions/*/*.jsonl.")).
								FontSize(11).TextColor(p.TextDim)
						})
						return
					}
					for gIdx, grp := range groups {
						g := grp
						ui.Column(c.Key(fmt.Sprintf("ai-imp-grp-%d-%s", gIdx, g.WorkspaceRoot))).FillWidth().Gap(4).Padding(4, 0).Children(func() {
							ui.Row(c).FillWidth().Padding(4, 6).Gap(6).AlignItems(ui.Center).
								Radius(5).Background(p.GroupBg).Children(func() {
								theme.DrawIcon(c, theme.IconFolder, 12, p.TextMuted)
								ui.Text(c, g.WorkspaceName).FontSize(11.5).Bold().TextColor(p.Text).Shrink(0)
								if g.MatchesCurrent {
									ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.16)).Shrink(0).Children(func() {
										ui.Text(c, a.tr("当前项目", "Current")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
									})
								}
								ui.Text(c, g.WorkspaceRoot).FontSize(10).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								if g.UnimportedCount > 0 {
									if wincPillBtn(c, p, fmt.Sprintf("ai-imp-grp-btn-%d", gIdx),
										fmt.Sprintf(a.tr("导入该项目 (%d)", "Import Project (%d)"), g.UnimportedCount),
										false) {
										var toImport []ai.ExternalSession
										for _, s := range g.Sessions {
											if !s.AlreadyImported {
												toImport = append(toImport, s)
											}
										}
										targetWS := g.WorkspaceRoot
										if g.MatchesCurrent && a.eng != nil {
											targetWS = a.eng.RootDir()
										}
										a.importBatchExternalSessions(toImport, targetWS)
									}
								}
							})
							for _, it := range g.Sessions {
								a.aiImportHistoryRow(c, p, it, false)
							}
						})
					}
				})
			})

			// Footer summary
			ui.Row(c).FillWidth().Padding(8, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, a.tr("导入 Claude 对话会保留原 sessionId，继续发送可无缝 --resume 接续上下文；支持自动去重。",
					"Imported Claude sessions keep their sessionId for native --resume; duplicates are automatically skipped.")).
					FontSize(10.5).TextColor(p.TextDim).Grow(1).Wrap()
			})
		})
	})
}

func (a *App) aiImportHistoryRow(c *ui.Context, p theme.Palette, item ai.ExternalSession, showProject bool) {
	ext := item
	row := ui.Row(c.Key("ai-imp-row-"+ext.Source+"-"+ext.ExternalID)).FillWidth().Padding(7, 10).Gap(8).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border)
	if row.Hovered() {
		row.Background(p.Hover)
	}
	row.Children(func() {
		srcLabel := "Claude"
		srcCol := p.AIViolet
		if ext.Source == ai.ExternalSourceCodex {
			srcLabel = "Codex"
			srcCol = p.Accent
		}
		ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(srcCol.Alpha(0.15)).Shrink(0).Children(func() {
			ui.Text(c, srcLabel).FontSize(9.5).Bold().TextColor(srcCol).SingleLine()
		})

		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, ext.Title).FontSize(12).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
			meta := fmt.Sprintf("%s · %d%s", formatRelativeTime(ext.UpdatedAt), ext.TurnCount, a.tr("轮", " turns"))
			if ext.Model != "" {
				meta += " · " + ext.Model
			}
			if showProject && ext.WorkspaceName != "" {
				meta += " · " + ext.WorkspaceName
			}
			ui.Text(c, meta).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
		})

		if ext.AlreadyImported {
			ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(p.Success.Alpha(0.14)).Shrink(0).Children(func() {
				ui.Text(c, a.tr("已导入", "Imported")).FontSize(9.5).Bold().TextColor(p.Success).SingleLine()
			})
			if wincPillBtn(c, p, "ai-imp-open-"+ext.Source+"-"+ext.ExternalID, a.tr("打开", "Open"), false) {
				a.importSingleExternalSession(ext, true)
			}
		} else {
			if wincPillBtn(c, p, "ai-imp-do-"+ext.Source+"-"+ext.ExternalID, a.tr("导入", "Import"), ext.MatchesCurrentProject) {
				a.importSingleExternalSession(ext, ext.MatchesCurrentProject)
			}
		}
	})
}
