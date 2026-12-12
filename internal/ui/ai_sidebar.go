package ui

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/theme"
)

const (
	aiSidebarDefaultW float32 = 380
	aiSidebarMinW     float32 = 300
	aiSidebarMaxW     float32 = 620
	aiSmallScreenW    float32 = 1360
)

type aiStreamScroll struct {
	scroll          ui.ScrollState
	lastStreamSig   string
	lastScrollSess  string
	stickyBottom    bool
	lastScrollYSeen float32
}

type aiUIState struct {
	show        bool
	width       float32
	dragging    bool
	mgr         *ai.Manager
	activeID    string
	forkNext    bool
	input       string
	composer    ui.Handle
	attachments []ai.ContextAttachment
	aiStreamScroll

	// Interactive UI toggles
	popover              string // "", "sessions", "backend", "settings", "slash", "at", "scope"
	trayExpanded         bool   // collapsed to 1-line summary by default
	planExpanded         bool   // toggles full PlanSteps checklist bar
	questionCustomInput  string // custom free-text reply for AskUserQuestion card
	projectRulesCache    []string
	projectRulesRoot     string
	clipboardImageReader func() ([]byte, string, error) // optional test override
	expandedReadGrps     map[string]bool
	expandedTools        map[string]bool
	expandedThink        map[string]bool

	// Conversation List Popover
	sessionsScope   int // 0=当前工作区, 1=全部项目
	sessionsQuery   string
	sessionsCache   []ai.SessionSummary
	sessionsWSCount int
	sessionsDirty   bool
	sessionsScroll  ui.ScrollState
	renamingID      string
	renameInput     string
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
	mdOpts     *markdown.Options
	mdThemeSig string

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
}

func (a *App) initAI() {
	if a.ai.width < aiSidebarMinW || a.ai.width > aiSidebarMaxW {
		a.ai.width = aiSidebarDefaultW
	}
	a.ai.expandedReadGrps = make(map[string]bool)
	a.ai.expandedTools = make(map[string]bool)
	a.ai.expandedThink = make(map[string]bool)
	a.ai.fetchedModelsByID = make(map[string][]string)
	a.ai.acpProbing = make(map[string]bool)
	a.ai.editingPresetIdx = -1
	a.ai.sessionsDirty = true
	a.ai.slashDirty = true

	storeDir := ""
	if a.cfgPath != "" && a.cfgPath != config.DefaultPath() {
		storeDir = filepath.Join(filepath.Dir(a.cfgPath), "ai_sessions")
	}
	store := ai.NewSessionStore(storeDir)
	var notifyPending atomic.Bool
	a.ai.mgr = ai.NewManager(a.eng, store, func() {
		a.winMu.RLock()
		hasWin := a.win != nil
		a.winMu.RUnlock()
		if !hasWin {
			a.ai.sessionsDirty = true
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
				a.ai.sessionsDirty = true
				a.notifyScheduleApproval()
			})
		})
	})
	a.syncAIBackends()
	a.ensureActiveAISession()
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
	if a.ai.mgr != nil {
		if a.ai.activeID != "" {
			a.ai.mgr.Cancel(a.ai.activeID)
		}
	}
	a.clearFIMGhost()
	a.closeInlineAIEdit()
	a.ai.activeID = ""
	a.ai.forkNext = false
	a.ai.attachments = nil
	a.ai.popover = ""
	a.ai.planExpanded = false
	a.ai.questionCustomInput = ""
	a.ai.projectRulesCache = nil
	a.ai.projectRulesRoot = ""
	a.ai.schedules = aiScheduleView{}
	a.ai.importOpen = false
	a.ai.sessionsDirty = true
	a.ai.acpChecked = false
	a.initAI()
}

func (a *App) probeACPCLIsAsync(force bool) {
	if a.ai.mgr == nil || a.ai.acpChecking || (a.ai.acpChecked && !force) {
		return
	}
	// Avoid spawning external CLI probes during headless unit tests unless forced.
	if a.win == nil && !force {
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
	if a.win == nil {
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
	if a.ai.mgr == nil || backendID == "" {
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
	if a.win == nil && !force {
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
	if a.win == nil {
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
	if a.ai.mgr == nil || a.ai.importLoading {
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

	if a.win == nil {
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
	a.ai.sessionsDirty = true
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
	a.ai.sessionsDirty = true
	a.refreshAIImportHistoryAsync()
	if err != nil && imported == 0 {
		a.notifyToast(a.tr("批量导入失败", "Batch Import Failed"), err.Error(), "error")
		return
	}
	msg := fmt.Sprintf(a.tr("新增导入 %d 条，跳过已导入 %d 条", "Imported %d, skipped %d existing"), imported, skipped)
	a.notifyToast(a.tr("历史对话批量导入完成", "History Import Complete"), msg, "success")
	if last != nil && a.eng != nil && sameWorkspaceDir(last.WorkspaceRoot, a.eng.RootDir()) {
		a.ai.activeID = last.ID
		a.ai.forkNext = false
		a.ai.importOpen = false
	}
}

func (a *App) probeLocalCLIsAsync(force bool) {
	a.probeClaudeCLIAsync(force)
	a.probeACPCLIsAsync(force)
}

func (a *App) probeClaudeCLIAsync(force bool) {
	if a.ai.claudeChecking || (a.ai.claudeChecked && !force) {
		return
	}
	// Avoid spawning external CLI binaries during headless unit tests unless forced.
	if a.win == nil && !force {
		return
	}
	a.ai.claudeChecking = true
	go func() {
		st := ai.DetectClaudeCLI()
		if a.win != nil {
			a.win.Update(func() {
				a.ai.claudeStatus = st
				a.ai.claudeChecked = true
				a.ai.claudeChecking = false
				if st.Installed {
					a.probeClaudeModelsAsync(force)
				}
			})
		} else {
			a.ai.claudeStatus = st
			a.ai.claudeChecked = true
			a.ai.claudeChecking = false
		}
	}()
}

// probeClaudeModelsAsync queries Claude Code's stream-json initialize handshake
// in the background so exact model versions (e.g. "Opus 5.5" / "claude-opus-5-5"),
// per-model effort levels, and Fast Mode support appear in the model picker!
func (a *App) probeClaudeModelsAsync(force bool) {
	if a.ai.mgr == nil || a.ai.claudeModelsProbing {
		return
	}
	cb, ok := a.ai.mgr.Backend("claude_cli").(*ai.ClaudeCLIBackend)
	if !ok || cb == nil {
		return
	}
	if !force && (len(cb.AvailableModels()) > 0 || cb.Probed()) {
		return
	}
	if a.win == nil && !force {
		return
	}
	a.ai.claudeModelsProbing = true
	mgr := a.ai.mgr
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
		defer cancel()
		_ = cb.ProbeCapabilities(ctx)
	}
	if a.win == nil {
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

func (a *App) ensureActiveAISession() *ai.Session {
	if a.ai.mgr == nil || a.eng == nil {
		return nil
	}
	wsRoot := a.eng.RootDir()
	if a.ai.activeID != "" {
		if rt := a.ai.mgr.GetRuntime(wsRoot, a.ai.activeID); rt != nil && rt.Session != nil {
			return rt.Session
		}
	}
	// Try loading the most recent persisted session for this workspace.
	if list := a.ai.mgr.Store().List(wsRoot, ""); len(list) > 0 {
		if rt := a.ai.mgr.GetRuntime(wsRoot, list[0].ID); rt != nil && rt.Session != nil {
			a.ai.activeID = rt.Session.ID
			return rt.Session
		}
	}
	return a.newAIDraftSession()
}

func (a *App) newAIDraftSession() *ai.Session {
	if a.ai.mgr == nil || a.eng == nil {
		return nil
	}
	bID, bKind, model := a.defaultAIBackendAndModel()
	mode := ai.ModeAgent
	approval := a.defaultAIApproval()
	scope := ""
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
		if cur.Approval != "" {
			approval = cur.Approval
		}
		scope = cur.ScopeRoot
	}
	s := ai.NewDraftSession(a.eng.RootDir(), bID, bKind, model, mode, approval)
	s.ScopeRoot = scope
	a.ai.mgr.PutSession(s)
	a.ai.activeID = s.ID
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
		a.ai.input = prompt
		a.submitAIComposer()
		return
	}
	if strings.TrimSpace(prompt) != "" {
		if strings.TrimSpace(a.ai.input) == "" {
			a.ai.input = prompt
		} else {
			a.ai.input = strings.TrimSpace(a.ai.input) + "\n" + prompt
		}
	}
}

func (a *App) addAIAttachment(att ai.ContextAttachment) {
	for i, existing := range a.ai.attachments {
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

func (a *App) projectRuleFiles() []string {
	if a.eng == nil {
		return nil
	}
	var rootDirs []string
	for _, r := range a.eng.WorkspaceRoots() {
		if strings.TrimSpace(r.Dir) != "" {
			rootDirs = append(rootDirs, r.Dir)
		}
	}
	if len(rootDirs) == 0 && a.eng.RootDir() != "" {
		rootDirs = []string{a.eng.RootDir()}
	}
	key := strings.Join(rootDirs, "|")
	if key == "" {
		return nil
	}
	if a.ai.projectRulesRoot == key {
		return a.ai.projectRulesCache
	}
	_, names := ai.LoadProjectRules(rootDirs)
	a.ai.projectRulesRoot = key
	a.ai.projectRulesCache = names
	return names
}

func (a *App) aiFollowUpSuggestions(sess ai.Session, reviews []engine.AgentFileReview) []ai.FollowUpSuggestion {
	if a.ai.mgr == nil {
		return nil
	}
	ide := ai.IDEContextState{
		ReviewFileCount: len(reviews),
		HasGitChanges:   len(a.gitStatus.Staged)+len(a.gitStatus.Unstaged)+len(a.gitStatus.Conflicts) > 0,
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
	return ai.BuildFollowUpSuggestions(sess, a.ai.mgr.SuggestedPrompt(sess.ID), ide)
}

func (a *App) acceptAIFollowUp(sess ai.Session, s ai.FollowUpSuggestion, sendNow bool) {
	if a.ai.mgr == nil || strings.TrimSpace(s.Prompt) == "" {
		return
	}
	if s.SwitchToAgent && sess.Mode == ai.ModePlan {
		a.ai.mgr.UpdateSession(sess.ID, func(st *ai.Session) {
			st.Mode = ai.ModeAgent
		})
	}
	if sendNow {
		if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
			a.sendRawAIPrompt(rt.Session, s.Prompt)
		}
		return
	}
	a.ai.input = s.Prompt
	a.ai.lastObservedInput = s.Prompt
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
		if a.win == nil {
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
	if a.ai.mgr == nil {
		return
	}
	prompt := strings.TrimSpace(a.ai.input)
	if prompt == "" {
		if len(a.ai.attachments) == 0 {
			return
		}
		hasImg := false
		for _, att := range a.ai.attachments {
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
	}
	sess := a.ensureActiveAISession()
	if sess == nil {
		return
	}
	// Handle `/` slash commands first!
	if cmdName, args, isSlash := ai.ParseSlashInput(prompt); isSlash && cmdName != "" {
		if a.tryHandleSlashSubmit(sess, cmdName, args) {
			return
		}
	}
	a.sendRawAIPrompt(sess, prompt)
}

func (a *App) sendRawAIPrompt(sess *ai.Session, prompt string) {
	if a.ai.mgr == nil || sess == nil {
		return
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return
	}
	// Block new sends while a Sticky Approval Card or AskUserQuestion Card is waiting for user decision.
	if a.ai.mgr.PendingApproval(sess.ID) != nil || a.ai.mgr.PendingQuestion(sess.ID) != nil {
		a.statusMsg = a.tr("请先处理 AI 面板中待确认的操作或问题", "Resolve pending AI approval or question first")
		return
	}
	if a.ai.mgr.IsRunning(sess.ID) {
		if a.ai.mgr.QueueFollowUp(sess.ID, prompt) {
			a.ai.input = ""
			a.ai.lastObservedInput = ""
			a.statusMsg = a.tr("已加入 AI 排队补充提示", "Queued follow-up prompt")
		}
		return
	}

	// Ensure backend is registered; fall back gracefully if user deleted a preset.
	backendID := sess.BackendID
	if a.ai.mgr.Backend(backendID) == nil {
		bID, bKind, model := a.defaultAIBackendAndModel()
		backendID = bID
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
			s.BackendID = bID
			s.BackendKind = bKind
			if s.Model == "" {
				s.Model = model
			}
		})
	}

	attach := append([]ai.ContextAttachment(nil), a.ai.attachments...)
	if err := a.ai.mgr.SendPrompt(sess, backendID, prompt, attach, a.ai.forkNext); err != nil {
		a.notifyToast(a.tr("AI 发送失败", "AI Send Failed"), err.Error(), "error")
		if a.ai.input == "" && len(attach) == 0 {
			a.ai.input, a.ai.lastObservedInput = prompt, prompt
		}
		return
	}
	a.ai.forkNext = false
	a.ai.input = ""
	a.ai.lastObservedInput = ""
	a.ai.attachments = nil
	a.ai.popover = ""
	a.ai.sessionsDirty = true
}

func (a *App) refreshAISlashCommands() []ai.SlashCommand {
	if !a.ai.slashDirty && len(a.ai.slashCommands) > 0 {
		return a.ai.slashCommands
	}
	var rootDirs []string
	if a.eng != nil {
		for _, r := range a.eng.WorkspaceRoots() {
			rootDirs = append(rootDirs, r.Dir)
		}
	}
	var cliCmds []string
	if a.ai.mgr != nil {
		cliCmds = a.ai.mgr.CLISlashCommands()
	}
	a.ai.slashCommands = ai.DiscoverSlashCommands(rootDirs, cliCmds)
	a.ai.slashDirty = false
	return a.ai.slashCommands
}

func (a *App) tryHandleSlashSubmit(sess *ai.Session, cmdName, args string) bool {
	all := a.refreshAISlashCommands()
	var matched *ai.SlashCommand
	for i := range all {
		c := &all[i]
		if strings.EqualFold(c.Name, cmdName) {
			matched = c
			break
		}
		for _, al := range c.Aliases {
			if strings.EqualFold(al, cmdName) {
				matched = c
				break
			}
		}
		if matched != nil {
			break
		}
	}

	clearInput := func() {
		a.ai.input = ""
		a.ai.lastObservedInput = ""
		a.ai.popover = ""
	}

	if matched == nil {
		// On Claude Code CLI or ACP CLI, unknown `/cmd` may be a CLI built-in or plugin command: forward natively!
		if sess.BackendKind == ai.BackendClaudeCLI || sess.BackendKind == ai.BackendACP {
			return false
		}
		a.statusMsg = fmt.Sprintf(a.tr("未知命令 /%s，输入 /help 查看全部命令", "Unknown command /%s; type /help"), cmdName)
		return true
	}

	switch matched.Name {
	case "model":
		clearInput()
		if args == "" {
			a.ai.popover = "settings"
			a.ai.customModelInput = sess.Model
			a.ai.customModelOpen = false
			a.probeClaudeCLIAsync(false)
			return true
		}
		a.applyAIModelSelection(sess.ID, sess.BackendID, sess.BackendKind, args)
		a.notifyToast(a.tr("已切换 AI 模型", "Model Updated"), args, "info")
		return true

	case "effort":
		clearInput()
		if args == "" {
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
			a.ai.popover = "settings"
			a.statusMsg = fmt.Sprintf(a.tr("不支持的思考强度 %q（可选 minimal/low/medium/high/xhigh/max）", "Unknown effort %q"), args)
			return true
		}
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Effort = ef })
		lbl := ef
		if lbl == "" {
			lbl = a.tr("默认", "default")
		}
		a.notifyToast(a.tr("已调整思考强度", "Reasoning Effort Updated"), lbl, "info")
		return true

	case "fast":
		clearInput()
		cur := ai.IsFastServiceTier(sess.ServiceTier)
		nextOn := !cur
		switch strings.ToLower(strings.TrimSpace(args)) {
		case "on", "true", "1", "fast", "priority":
			nextOn = true
		case "off", "false", "0", "default", "standard":
			nextOn = false
		}
		a.setAIFastMode(sess, nextOn)
		return true

	case "permission":
		clearInput()
		if args == "" {
			a.ai.popover = "settings"
			return true
		}
		switch strings.ToLower(args) {
		case "review", "acceptedits", "accept_edits", "default":
			a.applyAIPermissionPolicy(sess.ID, ai.ApprovalReview)
		case "auto":
			a.applyAIPermissionPolicy(sess.ID, ai.ApprovalAuto)
		case "bypass", "bypasspermissions", "yolo":
			a.applyAIPermissionPolicy(sess.ID, ai.ApprovalBypass)
		case "dontask", "dont_ask", "readonly":
			a.applyAIPermissionPolicy(sess.ID, ai.ApprovalReadOnly)
		case "plan":
			a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Mode = ai.ModePlan })
			a.notifyToast(a.tr("已切换模式", "Mode Updated"), "Plan (只读规划)", "info")
		case "ask":
			a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Mode = ai.ModeAsk })
			a.notifyToast(a.tr("已切换模式", "Mode Updated"), "Ask (只读问答)", "info")
		case "agent":
			a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Mode = ai.ModeAgent })
			a.notifyToast(a.tr("已切换模式", "Mode Updated"), "Agent", "info")
		default:
			a.ai.popover = "settings"
			a.statusMsg = fmt.Sprintf(a.tr("未识别权限 %q，已打开会话设置", "Unknown policy %q"), args)
		}
		return true

	case "agent":
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Mode = ai.ModeAgent })
		a.statusMsg = a.tr("已切换到 Agent 模式", "Switched to Agent mode")
		if args != "" {
			a.sendRawAIPrompt(sess, args)
		} else {
			clearInput()
		}
		return true

	case "plan":
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Mode = ai.ModePlan })
		a.statusMsg = a.tr("已切换到 Plan 只读规划模式", "Switched to Plan mode")
		if args != "" {
			a.sendRawAIPrompt(sess, args)
		} else {
			clearInput()
		}
		return true

	case "ask":
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) { s.Mode = ai.ModeAsk })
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
		if forked, err := a.ai.mgr.ForkSession(sess.WorkspaceRoot, sess.ID); err == nil && forked != nil {
			a.ai.activeID = forked.ID
			a.ai.forkNext = forked.CLISessionID != ""
			a.ai.sessionsDirty = true
			a.notifyToast(a.tr("已创建对话分支", "Forked Conversation"), forked.Title, "info")
		}
		return true

	case "export":
		clearInput()
		snap, _, _, ok := a.ai.mgr.SnapshotSession(sess.ID)
		if ok {
			a.pendingClipboard = ai.ExportMarkdown(&snap)
			a.notifyToast(a.tr("已导出 Markdown", "Exported Markdown"), a.tr("已复制完整对话到剪贴板", "Copied conversation to clipboard"), "success")
		}
		return true

	case "help":
		clearInput()
		a.ai.mgr.AppendLocalNote(sess.ID, "/help", buildAISlashHelpMarkdown())
		return true

	case "compact":
		if sess.BackendKind == ai.BackendClaudeCLI {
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

	// Local .claude/commands/*.md, .agents/skills/*/SKILL.md, or Claude CLI slash command
	if sess.BackendKind == ai.BackendClaudeCLI && (matched.Source == "cli" || matched.Source == "claude_cmd") {
		raw := "/" + matched.Name
		if args != "" {
			raw += " " + args
		}
		a.sendRawAIPrompt(sess, raw)
		return true
	}
	if matched.FilePath != "" {
		expanded := ai.ReadLocalCommandPrompt(matched.FilePath, args)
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

func buildAISlashHelpMarkdown() string {
	return strings.TrimSpace(`
### 可用斜杠命令（输入 ` + "`/`" + ` 唤起）

- ` + "`/model [模型名]`" + `：打开会话设置，或直接切换模型（如 ` + "`/model opus`" + `、` + "`/model gpt-5.4`" + `）
- ` + "`/effort [default|minimal|low|medium|high|xhigh|max]`" + `：切换模型思考强度
- ` + "`/fast [on|off]`" + `：切换 ⚡ Fast 低延迟模式（` + "`priority / fast`" + `）
- ` + "`/permission [review|auto|bypass|dontAsk]`" + `：切换权限策略（别名 ` + "`/perm`" + `）
- ` + "`/agent`" + ` · ` + "`/plan [任务]`" + ` · ` + "`/ask [问题]`" + `：切换工作模式（` + "`⇧Tab`" + ` 快速开关 Plan 模式）
- ` + "`/review`" + ` · ` + "`/test`" + ` · ` + "`/fix`" + ` · ` + "`/explain`" + ` · ` + "`/debug`" + ` · ` + "`/diff`" + `：自动挂载 IDE 上下文并执行任务
- ` + "`/new`" + `（` + "`/clear`" + `）· ` + "`/import`" + ` · ` + "`/fork`" + ` · ` + "`/compact`" + ` · ` + "`/export`" + `：会话管理与按项目导入本机历史
- 自动发现项目与主目录下的 ` + "`.claude/commands/*.md`" + ` 与 ` + "`.agents/skills/*/SKILL.md`" + `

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

func (a *App) setAIFastMode(sess *ai.Session, enable bool) {
	if sess == nil || a.ai.mgr == nil {
		return
	}
	tier := ""
	if enable {
		tier = a.fastTierForSession(*sess)
		if tier == "" {
			if sess.BackendKind == ai.BackendClaudeCLI || sess.BackendID == "claude_cli" {
				tier = "fast"
			} else {
				tier = "priority"
			}
		}
	}
	a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.ServiceTier = tier
	})
	if enable {
		a.statusMsg = a.tr("已开启 ⚡ Fast 低延迟模式", "Fast Mode enabled")
	} else {
		a.statusMsg = a.tr("已关闭 Fast 模式", "Fast Mode disabled")
	}
}

func (a *App) toggleAIPlanMode(sess ai.Session) {
	next := ai.ModePlan
	if sess.Mode == ai.ModePlan {
		next = ai.ModeAgent
	}
	a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.Mode = next
	})
	if next == ai.ModePlan {
		a.statusMsg = a.tr("已开启 Plan 只读规划模式 (⇧Tab 退出)", "Plan Mode ON (⇧Tab to exit)")
	} else {
		a.statusMsg = a.tr("已返回 Agent 编码模式", "Returned to Agent Mode")
	}
}

func (a *App) applyAIModelSelection(sessionID, backendID string, kind ai.BackendKind, model string) {
	model = strings.TrimSpace(model)
	if strings.EqualFold(model, "default") {
		model = ""
	}
	a.ai.mgr.UpdateSession(sessionID, func(s *ai.Session) {
		s.BackendID = backendID
		s.BackendKind = kind
		s.Model = model
	})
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
}

func (a *App) applyAIPermissionPolicy(sessionID string, pol ai.ApprovalPolicy) {
	a.ai.mgr.UpdateSession(sessionID, func(s *ai.Session) {
		s.Mode = ai.ModeAgent
		s.Approval = pol
	})
	a.cfg.AI.DefaultApproval = string(pol)
	a.persistSettings()
	a.statusMsg = fmt.Sprintf(a.tr("已切换 AI 权限：%s", "AI Permission: %s"), permissionShortLabel(pol, a.cfg.Locale == "en"))
}

func (a *App) fetchModelsForActivePreset(preset config.AIProviderPreset) {
	if a.ai.fetchingModelsFor == preset.ID {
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
	if a.win == nil {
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

// applyMarkdownCodeToActiveEditor applies a Markdown code block to the active
// editor buffer protected by a Pre-Turn Checkpoint so the user gets full Hunk
// ✓ / ✕ review rather than destructive blind cursor insertion.
func (a *App) applyMarkdownCodeToActiveEditor(code string) {
	tab := a.currentTab()
	if tab == nil || tab.doc == nil {
		a.notifyToast(a.tr("无法应用代码", "Cannot Apply Code"), a.tr("请先在编辑器中打开目标文件", "Open a target file in the editor first"), "warning")
		return
	}
	if a.warnExternalReadOnly(tab.doc) {
		return
	}
	doc := tab.doc
	a.eng.CapturePreEditSnapshot(doc.AbsPath)
	sel := tab.editor.Selection()
	if !sel.Empty() {
		doc.Buffer.Edit(editor.Edit{Start: sel.Start(), End: sel.End(), Text: code})
	} else {
		// Replace whole buffer when snippet looks like a full Go/source file;
		// otherwise insert at current cursor line cleanly.
		trimmed := strings.TrimSpace(code)
		if strings.HasPrefix(trimmed, "package ") || strings.HasPrefix(trimmed, "<!DOCTYPE") || strings.HasPrefix(trimmed, "{") && doc.Buffer.Len() < 4096 {
			doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: code})
		} else {
			cur := tab.editor.Cursor()
			doc.Buffer.Edit(editor.Edit{Start: cur, End: cur, Text: code})
		}
	}
	a.eng.MarkAgentEdited(doc.AbsPath)
	a.scheduleLSPSync(doc)
	a.notifyToast(
		a.tr("已应用到缓冲区待审阅", "Applied to Buffer for Review"),
		fmt.Sprintf("%s · %s", doc.RelPath, a.tr("可在编辑区逐块 ✓ 接受或 ✕ 撤销", "Review hunks inline with ✓ / ✕")),
		"info",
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

func (a *App) ensureAIMarkdownOptions(c *ui.Context, p theme.Palette) *markdown.Options {
	sig := fmt.Sprintf("%s:%v:%.1f", p.ID, p.Dark, a.cfg.FontSize)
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
						Background(pal.FrameBg.Alpha(0.55)).BorderWidth(0, 0, 1, 0).BorderColor(pal.Border).Children(func() {
						lang := b.Language
						if lang == "" {
							lang = "code"
						}
						ui.Text(bc, lang).FontSize(10.5).Bold().TextColor(pal.TextDim).Grow(1).SingleLine()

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
							applyBtn := ui.Row(bc.Key("cb-apply")).Height(20).Padding(0, 6).Gap(3).AlignItems(ui.Center).
								Radius(4).Background(pal.AIViolet.Alpha(0.14)).Cursor(ui.CursorPointer)
							if applyBtn.Hovered() {
								applyBtn.Background(pal.AIViolet.Alpha(0.24))
							}
							applyBtn.Children(func() {
								theme.DrawIcon(bc, theme.IconCheck, 10, pal.AIViolet)
								ui.Text(bc, a.tr("应用", "Apply")).FontSize(10.5).Bold().TextColor(pal.AIViolet).SingleLine()
							})
							if applyBtn.Clicked() {
								a.applyMarkdownCodeToActiveEditor(b.Code())
							}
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
		a.ai.mdOpts.Theme = buildMarkdownTheme(p, 12.5)
		a.ai.mdThemeSig = sig
	}
	return a.ai.mdOpts
}

// aiSidebarView renders the right-docked native AI Agent Island (v2 design).
func (a *App) aiSidebarView(c *ui.Context, p theme.Palette) {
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
	sess, running, queued, ok := a.ai.mgr.SnapshotSession(a.ai.activeID)
	if !ok {
		return
	}
	pending := a.ai.mgr.PendingApproval(sess.ID)
	pendingQ := a.ai.mgr.PendingQuestion(sess.ID)
	backend := a.ai.mgr.Backend(sess.BackendID)
	var caps ai.BackendCapabilities
	backendName := sess.BackendID
	if backend != nil {
		caps = backend.Capabilities()
		backendName = backend.Name()
	}
	reviews := a.eng.AgentEditedReviews()
	var suggestions []ai.FollowUpSuggestion
	if !running && pending == nil && pendingQ == nil {
		suggestions = a.aiFollowUpSuggestions(sess, reviews)
	}

	// Scoped shortcuts for Sticky Approval Card / Question Card when visible!
	if pending != nil {
		if c.Shortcut(ui.Cmd, ui.KeyEnter) {
			a.ai.mgr.ResolveApproval(sess.ID, ai.DecisionAllowOnce)
		}
		if c.Shortcut(0, ui.KeyEscape) {
			a.ai.mgr.ResolveApproval(sess.ID, ai.DecisionDeny)
		}
	} else if pendingQ != nil {
		if c.Shortcut(0, ui.KeyEscape) {
			a.ai.questionCustomInput = ""
			a.ai.mgr.ResolveQuestion(sess.ID, "")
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
			a.aiScheduleRunningBar(c, p)

			// 2. Scrollable Message Stream (or Empty State Launchpad)
			a.aiConversationStream(c, p, sess, running)

			// 3. Sticky Pending Approval Card (pinned above Review Tray & Composer!)
			if pending != nil {
				a.aiStickyApprovalCard(c, p, pending)
			}

			// 4. Interactive AskUserQuestion Card (pinned above Composer!)
			if pendingQ != nil {
				a.aiPendingQuestionCard(c, p, pendingQ)
			}

			// 5. Structured Plan Steps Progress Strip
			if len(sess.PlanSteps) > 0 {
				a.aiPlanStepsBar(c, p, sess.PlanSteps)
			}

			// 6. Collapsible 1-line Review Tray (collapsed by default!)
			if len(reviews) > 0 {
				a.aiReviewTray(c, p, reviews)
			}

			// 7. Queued Follow-Up indicator (while running)
			if len(queued) > 0 {
				ui.Row(c.Key("ai-queued-bar")).FillWidth().Padding(5, 10).Gap(6).AlignItems(ui.Center).
					Background(p.AIViolet.Alpha(0.10)).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
					ui.Textf(c, a.tr("已排队补充 (%d)：%s", "Queued (%d): %s"), len(queued), queued[0]).
						FontSize(11).TextColor(p.AIViolet).Grow(1).SingleLine().Ellipsis("…")
				})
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
			if !running && pending == nil && pendingQ == nil && strings.TrimSpace(a.ai.input) == "" && len(suggestions) > 0 {
				a.aiFollowUpBar(c, p, sess, suggestions)
			}

			// 10. Composer Card (Chips + TextArea + / @ 🖼 Settings ⚡ Scope · Context% · Send/Stop)
			a.aiComposerView(c, p, sess, running, pending != nil || pendingQ != nil, caps, suggestions)
		})

		// Floating Popovers inside the AI Island (Conversation List / Backend / Session Settings / Slash / @ Context / Scope)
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
		}
	})
}

func (a *App) aiHeaderBar(c *ui.Context, p theme.Palette, sess ai.Session, backendName string, running bool) {
	rightPad := float32(8)
	if tbRight := c.TitleBar().Right; tbRight > 0 {
		rightPad += tbRight
	}
	ui.Row(c.Key("ai-header")).FillWidth().Height(theme.TopBarHeight).Shrink(0).Padding(0, rightPad, 0, 10).Gap(4).
		AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		// Left: Clickable Session Title opening Conversation List Popover
		titleBtn := ui.Row(c.Key("ai-sessions-trigger")).Height(26).Padding(0, 6).Gap(5).
			AlignItems(ui.Center).Grow(1).MinWidth(0).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
		if a.ai.popover == "sessions" {
			titleBtn.Background(p.Selected)
		} else if titleBtn.Hovered() {
			titleBtn.Background(p.Hover)
		}
		titleBtn.Children(func() {
			if running {
				loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
			} else {
				theme.DrawIcon(c, theme.IconAI, 13, p.AIViolet)
			}
			title := sess.Title
			if strings.TrimSpace(title) == "" {
				title = a.tr("新对话", "New Chat")
			}
			ui.Text(c, title).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			theme.DrawIcon(c, theme.IconChevD, 9.5, p.TextDim)
		})
		if titleBtn.Clicked() {
			if a.ai.popover == "sessions" {
				a.ai.popover = ""
			} else {
				a.ai.popover = "sessions"
				a.ai.sessionsDirty = true
				a.ai.renamingID = ""
				a.ai.deleteConfirmID = ""
			}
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
			ui.Text(c, shortBackendName(backendName)).FontSize(10.5).Bold().TextColor(p.Text).SingleLine()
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

		if wincPillBtn(c, p, "ai-schedules-trigger", a.tr("定时任务", "Tasks"), false) {
			a.showSchedulePage("")
			a.scheduleStatusChanged(a.workspaceScheduleStore())
			a.ai.popover = "schedules"
		}
		// Right action cluster: New (+), Settings (⚙), Close (×)
		if wincIconBtn(c, p, "ai-new-chat", theme.IconPlus, 24, false, false, a.tr("新建对话", "New Conversation")) {
			a.newAIDraftSession()
			a.ai.composer.Focus(c)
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
		if strings.EqualFold(opt.ID, m) || (opt.ResolvedID != "" && strings.EqualFold(opt.ResolvedID, m)) {
			return opt.Label
		}
	}
	return m
}

func (a *App) aiConversationStream(c *ui.Context, p theme.Palette, sess ai.Session, running bool) {
	mdOpts := a.ensureAIMarkdownOptions(c, p)
	state, key := &a.ai.aiStreamScroll, "ai-chat-scroll"
	if a.ai.popover == "schedules" && a.ai.schedules.page == "transcript" {
		state, key = &a.ai.schedules.transcriptScroll, "ai-scheduled-chat-scroll"
	}

	// Track sticky-bottom auto-scroll across streaming text, thinking, tool, and error blocks.
	if state.lastScrollSess != sess.ID {
		state.lastScrollSess = sess.ID
		state.stickyBottom = true
		state.lastStreamSig = ""
		state.lastScrollYSeen = 0
		state.scroll.ScrollTo(0, state.scroll.MaxY, ui.Animation{})
	} else if state.scroll.MaxY > 0 {
		distFromBottom := state.scroll.MaxY - state.scroll.Y
		if state.scroll.Y < state.lastScrollYSeen-6 && distFromBottom > 24 {
			// User explicitly scrolled upward: pause auto-scroll until they return near bottom.
			state.stickyBottom = false
		} else if distFromBottom <= 36 {
			state.stickyBottom = true
		}
		state.lastScrollYSeen = state.scroll.Y
	}
	var contentLen int
	if n := len(sess.Messages); n > 0 {
		last := sess.Messages[n-1]
		for _, blk := range last.Blocks {
			contentLen += len(blk.Text)
			if blk.Tool != nil {
				contentLen += len(blk.Tool.Output) + len(blk.Tool.InputJSON) + len(blk.Tool.Target)
			}
		}
	}
	streamSig := fmt.Sprintf("%s:%d:%d:%v", sess.ID, len(sess.Messages), contentLen, running)
	if streamSig != state.lastStreamSig {
		state.lastStreamSig = streamSig
		if state.stickyBottom {
			state.scroll.ScrollTo(0, state.scroll.MaxY+1000, ui.Animation{})
		}
	}

	ui.Scroll(c.Key(key)).Grow(1).FillWidth().MinHeight(0).TrackScroll(&state.scroll).Children(func() {
		ui.Column(c).FillWidth().Padding(10, 10, 14, 10).Gap(10).Children(func() {
			if len(sess.Messages) == 0 {
				a.aiEmptyLaunchpad(c, p, sess)
				return
			}
			for i, msg := range sess.Messages {
				if msg.Role == "user" {
					a.aiUserMessageCard(c, p, msg, i)
				} else {
					a.aiAssistantMessageCard(c, p, msg, i, running && i == len(sess.Messages)-1, mdOpts)
					if msg.Done && msg.Error == "" && msg.ScheduleProposal != nil && a.ai.popover != "schedules" {
						a.aiScheduleProposalCard(c, p, sess, msg)
					}
				}
			}
		})
	})
}

func (a *App) aiEmptyLaunchpad(c *ui.Context, p theme.Palette, sess ai.Session) {
	ui.Column(c.Key("ai-empty-launchpad")).FillWidth().Padding(16, 4, 8, 4).Gap(12).Children(func() {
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
					a.ai.input = fmt.Sprintf(a.tr("请阅读 %s 并简要说明它的核心职责与关键调用链路。", "Read %s and summarize its responsibilities and call flow."), rel)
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
					a.ai.input = a.tr("请分析附带的失败测试用例，定位根因并在编辑缓冲区修复，最后重新运行测试验证。", "Diagnose the failing tests, fix the root cause in live buffers, and re-run go test.")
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
					a.ai.input = a.tr("请检查当前工作区的 LSP 诊断和 Git 未提交修改，指出潜在问题并给出修复建议。", "Inspect current LSP diagnostics and uncommitted Git changes, then highlight issues.")
					a.submitAIComposer()
				})
		}

		if a.eng.IsMultiRoot() {
			starterCard("multi-root",
				fmt.Sprintf(a.tr("跨多根目录工作区分析 (%d 个项目)", "Cross-Root Analysis (%d folders)"), len(a.eng.WorkspaceRoots())),
				a.tr("列出已挂载的根目录依赖关系与调用路径", "Inspect relationships across all mounted workspace roots"),
				func() {
					a.ai.input = a.tr("请先查看 workspace_roots，并简要总结当前多根目录工作区各项目的结构与关联。", "Inspect workspace_roots and summarize how the mounted projects relate to each other.")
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
	ui.Column(c.Key(fmt.Sprintf("ai-user-%s-%d", msg.ID, idx))).FillWidth().Padding(8, 10).Gap(5).
		Radius(theme.RadiusTab).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
		if len(msg.Attachments) > 0 {
			ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
				for aiIdx, att := range msg.Attachments {
					ui.Row(c.Key(fmt.Sprintf("um-att-%d", aiIdx))).Height(18).Padding(0, 6).Gap(3).AlignItems(ui.Center).
						Radius(4).Background(p.AIViolet.Alpha(0.12)).Children(func() {
						ui.Text(c, "@"+att.Label).FontSize(10).TextColor(p.AIViolet).SingleLine()
					})
				}
			})
		}
		ui.Text(c, msg.Text).FontSize(12.5).TextColor(p.Text).Wrap()

		// Pre-Turn Checkpoint Restore action ("↺ 回到此处") — preserves user's unsaved edits!
		if a.ai.popover != "schedules" && msg.CheckpointID != "" && a.eng != nil && a.eng.HasCheckpoint(msg.CheckpointID) {
			ui.Row(c).FillWidth().Children(func() {
				ui.Box(c).Grow(1)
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
			})
		}
	})
}

type aiDisplaySegment struct {
	kind      string // "thinking", "text", "read_group", "tool"
	blockIdx  int
	block     ai.ContentBlock
	readTools []*ai.ToolCallBlock
	groupKey  string
}

func groupAssistantBlocks(msgID string, blocks []ai.ContentBlock) []aiDisplaySegment {
	var segs []aiDisplaySegment
	for i := 0; i < len(blocks); i++ {
		blk := blocks[i]
		if blk.Type == "tool" && blk.Tool != nil && blk.Tool.ReadOnly {
			start := i
			var group []*ai.ToolCallBlock
			for i < len(blocks) && blocks[i].Type == "tool" && blocks[i].Tool != nil && blocks[i].Tool.ReadOnly {
				group = append(group, blocks[i].Tool)
				i++
			}
			i--
			segs = append(segs, aiDisplaySegment{
				kind:      "read_group",
				blockIdx:  start,
				readTools: group,
				groupKey:  fmt.Sprintf("%s-rg-%d", msgID, start),
			})
			continue
		}
		segs = append(segs, aiDisplaySegment{
			kind:     blk.Type,
			blockIdx: i,
			block:    blk,
		})
	}
	return segs
}

func (a *App) aiAssistantMessageCard(c *ui.Context, p theme.Palette, msg ai.Message, msgIdx int, isStreaming bool, mdOpts *markdown.Options) {
	ui.Column(c.Key(fmt.Sprintf("ai-asst-%s-%d", msg.ID, msgIdx))).FillWidth().Gap(6).Children(func() {
		segs := groupAssistantBlocks(msg.ID, msg.Blocks)
		for _, seg := range segs {
			switch seg.kind {
			case "thinking":
				a.aiThinkingAccordion(c, p, fmt.Sprintf("%s-th-%d", msg.ID, seg.blockIdx), seg.block, isStreaming && !msg.Done)
			case "read_group":
				a.aiReadOnlyToolGroup(c, p, seg.groupKey, seg.readTools)
			case "tool":
				if seg.block.Tool != nil {
					a.aiSideEffectToolCard(c, p, fmt.Sprintf("%s-tl-%d", msg.ID, seg.blockIdx), seg.block.Tool)
				}
			case "text":
				if strings.TrimSpace(seg.block.Text) != "" {
					blkKey := fmt.Sprintf("ai-md-%s-%d", msg.ID, seg.blockIdx)
					// Same tree slot for Stream -> View transition per MyGo docs!
					if msg.Done {
						markdown.View(c.Key(blkKey), seg.block.Text, mdOpts).FillWidth()
					} else {
						markdown.Stream(c.Key(blkKey), seg.block.Text, mdOpts).FillWidth()
					}
				}
			}
		}

		if isStreaming && len(msg.Blocks) == 0 && msg.Error == "" {
			ui.Row(c.Key("ai-thinking-init")).Gap(6).AlignItems(ui.Center).Padding(2, 2).Children(func() {
				loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
				ui.Text(c, a.tr("正在思考并连接工具…", "Thinking…")).FontSize(11.5).TextColor(p.TextMuted)
			})
		}

		if msg.Error != "" {
			ui.Row(c.Key("ai-msg-err")).FillWidth().Padding(7, 9).Gap(6).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.Error.Alpha(0.12)).BorderWidth(1).BorderColor(p.Error.Alpha(0.35)).Children(func() {
				theme.DrawIcon(c, theme.IconErrorCircle, 12, p.Error)
				ui.Text(c, msg.Error).FontSize(11).TextColor(p.Error).Grow(1).Wrap()
			})
		}
	})
}

func (a *App) aiThinkingAccordion(c *ui.Context, p theme.Palette, key string, blk ai.ContentBlock, active bool) {
	expanded := a.ai.expandedThink[key]
	ui.Column(c.Key("th-wrap-" + key)).FillWidth().Gap(4).Children(func() {
		hdr := ui.Row(c.Key("th-hdr-"+key)).FillWidth().Height(22).Padding(0, 6).Gap(5).
			AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
		if hdr.Hovered() {
			hdr.Background(p.Hover)
		}
		hdr.Children(func() {
			if active {
				loading.Arc(c, loading.Options{Size: 10, Color: p.AIViolet})
			} else {
				ic := theme.IconChevR
				if expanded {
					ic = theme.IconChevD
				}
				theme.DrawIcon(c, ic, 9, p.TextDim)
			}
			durLabel := a.tr("思考过程", "Thinking")
			if blk.Duration > 0 {
				durLabel = fmt.Sprintf(a.tr("思考过程 · %.1fs", "Thought for %.1fs"), float64(blk.Duration)/1000.0)
			}
			ui.Text(c, durLabel).FontSize(11).TextColor(p.TextDim).SingleLine()
		})
		if hdr.Clicked() {
			a.ai.expandedThink[key] = !expanded
		}
		if expanded {
			ui.Box(c).FillWidth().Padding(6, 8).Radius(theme.RadiusRow).Background(p.GroupBg.Alpha(0.7)).
				BorderWidth(0, 0, 0, 2).BorderColor(p.AIViolet.Alpha(0.45)).Children(func() {
				ui.Text(c, blk.Text).FontSize(11).TextColor(p.TextMuted).Wrap()
			})
		}
	})
}

// aiReadOnlyToolGroup collapses consecutive read-only tool calls into ONE
// clean line ("探索了 4 个文件 · 2 次搜索 ▸") per Reviewer #6.
func (a *App) aiReadOnlyToolGroup(c *ui.Context, p theme.Palette, key string, tools []*ai.ToolCallBlock) {
	expanded := a.ai.expandedReadGrps[key]
	anyRunning := false
	for _, t := range tools {
		if t.Running {
			anyRunning = true
			break
		}
	}
	summary := ai.SummarizeReadOnlyTools(tools)
	ui.Column(c.Key("rg-wrap-" + key)).FillWidth().Gap(3).Children(func() {
		row := ui.Row(c.Key("rg-row-"+key)).FillWidth().Height(24).Padding(0, 7).Gap(6).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg.Alpha(0.55)).Cursor(ui.CursorPointer)
		if row.Hovered() {
			row.Background(p.Hover)
		}
		row.Children(func() {
			if anyRunning {
				loading.Arc(c, loading.Options{Size: 10, Color: p.AIViolet})
			} else {
				theme.DrawIcon(c, theme.IconSearch, 10.5, p.TextMuted)
			}
			ui.Text(c, summary).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			ic := theme.IconChevR
			if expanded {
				ic = theme.IconChevD
			}
			theme.DrawIcon(c, ic, 9, p.TextDim)
		})
		if row.Clicked() {
			a.ai.expandedReadGrps[key] = !expanded
		}
		if expanded {
			ui.Column(c).FillWidth().Padding(2, 4, 2, 14).Gap(2).Children(func() {
				for ti, t := range tools {
					item := ui.Row(c.Key(fmt.Sprintf("rg-it-%s-%d", key, ti))).FillWidth().Height(20).Padding(0, 5).Gap(6).
						AlignItems(ui.Center).Radius(4)
					if !a.foreignSchedulePreview() && t.FilePath != "" {
						item.Cursor(ui.CursorPointer)
						if item.Hovered() {
							item.Background(p.Hover)
						}
					}
					item.Children(func() {
						dot := p.Success
						if t.IsError {
							dot = p.Error
						} else if t.Running {
							dot = p.AIViolet
						}
						ui.Box(c).Width(5).Height(5).Radius(2.5).Background(dot).Shrink(0)
						ui.Text(c, t.DisplayVerb).FontSize(10.5).TextColor(p.TextMuted).Shrink(0)
						ui.Text(c, t.Target).FontSize(10.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					})
					if !a.foreignSchedulePreview() && t.FilePath != "" && item.Clicked() {
						a.openAIFileLink(t.FilePath)
					}
				}
			})
		}
	})
}

func (a *App) aiSideEffectToolCard(c *ui.Context, p theme.Palette, key string, t *ai.ToolCallBlock) {
	expanded := a.ai.expandedTools[key]
	ui.Column(c.Key("tl-card-" + key)).FillWidth().Radius(theme.RadiusRow).Background(p.GroupBg).
		BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
		hdr := ui.Row(c.Key("tl-hdr-"+key)).FillWidth().Height(28).Padding(0, 8).Gap(6).
			AlignItems(ui.Center).Cursor(ui.CursorPointer)
		if hdr.Hovered() {
			hdr.Background(p.Hover)
		}
		jumpClicked := false
		hdr.Children(func() {
			if t.Running {
				loading.Arc(c, loading.Options{Size: 11, Color: p.AIViolet})
			} else if t.IsError {
				theme.DrawIcon(c, theme.IconErrorCircle, 11, p.Error)
			} else {
				theme.DrawIcon(c, theme.IconCheck, 11, p.Success)
			}
			ui.Text(c, t.DisplayVerb).FontSize(11).Bold().TextColor(p.Text).Shrink(0)
			target := t.Target
			if target == "" {
				target = t.Name
			}
			ui.Text(c, target).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

			if t.AddedLines > 0 {
				ui.Textf(c, "+%d", t.AddedLines).FontSize(10.5).Bold().TextColor(p.GitAdd).Shrink(0)
			}
			if t.DeletedLines > 0 {
				ui.Textf(c, "-%d", t.DeletedLines).FontSize(10.5).Bold().TextColor(p.GitDel).Shrink(0)
			}
			if !a.foreignSchedulePreview() && t.FilePath != "" && !t.Running {
				jump := ui.Row(c.Key("tl-jump-"+key)).Height(18).Padding(0, 5).AlignItems(ui.Center).
					Radius(4).Background(p.AIViolet.Alpha(0.14)).Cursor(ui.CursorPointer)
				if jump.Hovered() {
					jump.Background(p.AIViolet.Alpha(0.24))
				}
				jump.Children(func() {
					ui.Text(c, "Diff").FontSize(10).Bold().TextColor(p.AIViolet).SingleLine()
				})
				if jump.Clicked() {
					jumpClicked = true
					a.openAIFileLink(t.FilePath)
				}
			}
		})
		if !jumpClicked && hdr.Clicked() {
			a.ai.expandedTools[key] = !expanded
		}
		if expanded && (t.Output != "" || t.InputJSON != "") {
			out := strings.TrimSpace(t.Output)
			if out == "" {
				out = strings.TrimSpace(t.InputJSON)
			}
			if r := []rune(out); len(r) > 1200 {
				out = string(r[:1200]) + "\n…"
			}
			ui.Box(c).FillWidth().Padding(6, 8).Background(p.FrameBg.Alpha(0.6)).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, out).FontSize(10.5).TextColor(p.TextMuted).Wrap()
			})
		}
	})
}

// aiStickyApprovalCard pins high-impact tool confirmations directly above the
// Review Tray & Composer (NEVER scrolls out of view; supports ⌘↵ / Esc).
func (a *App) aiStickyApprovalCard(c *ui.Context, p theme.Palette, req *ai.PendingApproval) {
	verb, reason := req.Verb, req.Reason
	if UILocale() == "en" && req.ReasonEN != "" {
		verb, reason = req.ToolName, req.ReasonEN
	}
	ui.Column(c.Key("ai-sticky-approval")).FillWidth().Padding(9, 10).Gap(6).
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
				a.ai.mgr.ResolveApproval(req.SessionID, ai.DecisionDeny)
			}

			ui.Box(c).Grow(1)

			sessBtn := ui.Row(c.Key("ai-appr-sess")).Height(24).Padding(0, 8).Center().
				Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
			if sessBtn.Hovered() {
				sessBtn.Background(p.Hover)
			}
			sessBtn.Children(func() {
				ui.Text(c, a.tr("本会话允许", "Allow Session")).FontSize(10.5).TextColor(p.Text).SingleLine()
			})
			if sessBtn.Clicked() {
				a.ai.mgr.ResolveApproval(req.SessionID, ai.DecisionAllowSession)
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
				a.ai.mgr.ResolveApproval(req.SessionID, ai.DecisionAllowOnce)
			}
		})
	})
}

// aiReviewTray renders the collapsible 1-line multi-file review summary tray
// (collapsed by default per Reviewer #4 & v2 spec).
func (a *App) aiReviewTray(c *ui.Context, p theme.Palette, reviews []engine.AgentFileReview) {
	totalAdd, totalDel := 0, 0
	for _, r := range reviews {
		totalAdd += r.Added
		totalDel += r.Deleted
	}
	ui.Column(c.Key("ai-review-tray")).FillWidth().Background(p.AIViolet.Alpha(0.08)).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c.Key("ai-tray-bar")).FillWidth().Height(30).Padding(0, 8).Gap(5).AlignItems(ui.Center).Children(func() {
			toggle := ui.Row(c.Key("ai-tray-toggle")).Height(24).Padding(0, 4).Gap(4).AlignItems(ui.Center).
				Grow(1).MinWidth(0).Radius(4).Cursor(ui.CursorPointer)
			if toggle.Hovered() {
				toggle.Background(p.Hover)
			}
			toggle.Children(func() {
				ic := theme.IconChevR
				if a.ai.trayExpanded {
					ic = theme.IconChevD
				}
				theme.DrawIcon(c, ic, 9, p.AIViolet)
				theme.DrawIcon(c, theme.IconAI, 11, p.AIViolet)
				ui.Textf(c, a.tr("%d 文件待审阅", "%d file(s) to review"), len(reviews)).
					FontSize(11).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
				if totalAdd > 0 {
					ui.Textf(c, "+%d", totalAdd).FontSize(10.5).Bold().TextColor(p.GitAdd).Shrink(0)
				}
				if totalDel > 0 {
					ui.Textf(c, "-%d", totalDel).FontSize(10.5).Bold().TextColor(p.GitDel).Shrink(0)
				}
			})
			if toggle.Clicked() {
				a.ai.trayExpanded = !a.ai.trayExpanded
			}

			revAll := ui.Row(c.Key("ai-tray-revert-all")).Height(21).Padding(0, 7).Center().
				Radius(4).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
			if revAll.Hovered() {
				revAll.Background(p.Error.Alpha(0.14))
			}
			revAll.Children(func() {
				ui.Text(c, a.tr("全部撤销", "Revert All")).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
			})
			if revAll.Clicked() {
				a.revertAllAIEdits(reviews)
			}

			accAll := ui.Row(c.Key("ai-tray-accept-all")).Height(21).Padding(0, 7).Center().
				Radius(4).Background(p.Success.Alpha(0.18)).Cursor(ui.CursorPointer)
			if accAll.Hovered() {
				accAll.Background(p.Success.Alpha(0.28))
			}
			accAll.Children(func() {
				ui.Text(c, a.tr("全部接受", "Accept All")).FontSize(10.5).Bold().TextColor(p.Success).SingleLine()
			})
			if accAll.Clicked() {
				a.acceptAllAIEdits(reviews)
			}
		})

		if a.ai.trayExpanded {
			ui.Column(c).FillWidth().Padding(0, 8, 6, 8).Gap(2).Children(func() {
				for _, r := range reviews {
					row := ui.Row(c.Key("ai-tray-f-"+r.AbsPath)).FillWidth().Height(24).Padding(0, 6).Gap(5).
						AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
					if row.Hovered() {
						row.Background(p.Hover)
					}
					actionClicked := false
					row.Children(func() {
						ui.Text(c, r.RelPath).FontSize(11).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if r.Added > 0 {
							ui.Textf(c, "+%d", r.Added).FontSize(10).TextColor(p.GitAdd).Shrink(0)
						}
						if r.Deleted > 0 {
							ui.Textf(c, "-%d", r.Deleted).FontSize(10).TextColor(p.GitDel).Shrink(0)
						}
						rej := ui.Row(c.Key("ai-tf-rej-" + r.AbsPath)).Width(19).Height(19).Center().Radius(4).Cursor(ui.CursorPointer)
						if rej.Hovered() {
							rej.Background(p.Error.Alpha(0.16))
						}
						rej.Children(func() { theme.DrawIcon(c, theme.IconClose, 9.5, p.Error) })
						if rej.Clicked() {
							actionClicked = true
							if err := a.eng.RevertAgentEdit(r.AbsPath); err == nil {
								if tab, ok := a.tabs[r.AbsPath]; ok && tab.doc != nil {
									a.scheduleLSPSync(tab.doc)
								}
								a.requestFilesRefresh()
							}
						}
						acc := ui.Row(c.Key("ai-tf-acc-" + r.AbsPath)).Width(19).Height(19).Center().Radius(4).Cursor(ui.CursorPointer)
						if acc.Hovered() {
							acc.Background(p.Success.Alpha(0.16))
						}
						acc.Children(func() { theme.DrawIcon(c, theme.IconCheck, 9.5, p.Success) })
						if acc.Clicked() {
							actionClicked = true
							a.eng.ClearAgentEdited(r.AbsPath)
							a.refreshGit()
							a.requestFilesRefresh()
						}
					})
					if !actionClicked && row.Clicked() {
						a.openFileTab(r.AbsPath)
					}
				}
			})
		}
	})
}

func (a *App) acceptAllAIEdits(reviews []engine.AgentFileReview) {
	n := a.eng.AcceptAllAgentEdits()
	a.refreshGit()
	a.requestFilesRefresh()
	a.statusMsg = fmt.Sprintf(a.tr("已接受 %d 个文件的 AI 改动", "Accepted %d AI-edited file(s)"), n)
}

func (a *App) revertAllAIEdits(reviews []engine.AgentFileReview) {
	for _, r := range reviews {
		if err := a.eng.RevertAgentEdit(r.AbsPath); err == nil {
			if tab, ok := a.tabs[r.AbsPath]; ok && tab.doc != nil {
				a.scheduleLSPSync(tab.doc)
			}
		}
	}
	a.requestFilesRefresh()
	a.refreshGit()
	a.statusMsg = fmt.Sprintf(a.tr("已撤销 %d 个文件的 AI 改动（保留未保存编辑）", "Reverted %d AI-edited file(s) to pre-AI snapshot"), len(reviews))
}

func (a *App) aiPendingQuestionCard(c *ui.Context, p theme.Palette, q *ai.PendingQuestion) {
	answer := &a.ai.questionCustomInput
	if a.ai.popover == "schedules" && a.ai.schedules.page == "transcript" {
		answer = &a.ai.schedules.answer
	}

	ui.Column(c.Key("ai-question-card")).FillWidth().Padding(9, 10).Gap(6).
		Background(p.Accent.Alpha(0.10)).BorderWidth(1.5, 0, 0, 0).BorderColor(p.Accent).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			theme.DrawIcon(c, theme.IconAI, 13, p.Accent)
			hdr := strings.TrimSpace(q.Header)
			if hdr == "" {
				hdr = a.tr("AI 追问确认", "Agent Question")
			}
			ui.Text(c, hdr).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).SingleLine()
			skipBtn := ui.Row(c.Key("ai-q-skip")).Height(20).Padding(0, 6).Center().Radius(4).Cursor(ui.CursorPointer)
			if skipBtn.Hovered() {
				skipBtn.Background(p.Hover)
			}
			skipBtn.Children(func() {
				ui.Text(c, a.tr("跳过 (Esc)", "Skip")).FontSize(10).TextColor(p.TextDim).SingleLine()
			})
			if skipBtn.Clicked() {
				*answer = ""
				a.ai.mgr.ResolveQuestion(q.SessionID, "")
			}
		})
		ui.Text(c, q.Question).FontSize(11.5).TextColor(p.Text).Wrap()

		if len(q.Options) > 0 {
			ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
				for idx, opt := range q.Options {
					o := opt
					btn := ui.Row(c.Key(fmt.Sprintf("ai-q-opt-%d", idx))).Height(24).Padding(0, 9).Center().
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
						*answer = ""
						a.ai.mgr.ResolveQuestion(q.SessionID, o.Label)
					}
				}
			})
		}

		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			inp := ui.TextInput(c.Key("ai-q-custom"), answer).Grow(1).
				Placeholder(a.tr("或输入自定义回答…", "Or type a custom answer…"))
			sendAnswer := func() {
				ans := strings.TrimSpace(*answer)
				if ans == "" {
					return
				}
				*answer = ""
				a.ai.mgr.ResolveQuestion(q.SessionID, ans)
			}
			if inp.Focused() && c.Shortcut(0, ui.KeyEnter) {
				sendAnswer()
			}
			subBtn := ui.Row(c.Key("ai-q-submit")).Height(24).Padding(0, 10).Center().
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

func (a *App) aiPlanStepsBar(c *ui.Context, p theme.Palette, steps []ai.PlanStep) {
	doneCount := 0
	activeTitle := ""
	for _, st := range steps {
		if st.Status == "done" {
			doneCount++
		} else if activeTitle == "" && st.Status == "in_progress" {
			activeTitle = st.Title
		}
	}
	if activeTitle == "" {
		for _, st := range steps {
			if st.Status != "done" {
				activeTitle = st.Title
				break
			}
		}
	}
	if activeTitle == "" && len(steps) > 0 {
		activeTitle = steps[len(steps)-1].Title
	}

	ui.Column(c.Key("ai-plan-steps-bar")).FillWidth().Background(p.GroupBg.Alpha(0.75)).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		hdr := ui.Row(c.Key("ai-plan-steps-toggle")).FillWidth().Height(28).Padding(0, 10).Gap(6).
			AlignItems(ui.Center).Cursor(ui.CursorPointer)
		if hdr.Hovered() {
			hdr.Background(p.Hover)
		}
		hdr.Children(func() {
			ic := theme.IconChevR
			if a.ai.planExpanded {
				ic = theme.IconChevD
			}
			theme.DrawIcon(c, ic, 9, p.TextDim)
			badgeCol := p.AIViolet
			if doneCount == len(steps) {
				badgeCol = p.Success
			}
			ui.Textf(c, a.tr("计划 %d/%d", "Plan %d/%d"), doneCount, len(steps)).
				FontSize(10.5).Bold().TextColor(badgeCol).Shrink(0)
			ui.Text(c, "·").FontSize(10).TextColor(p.TextDim).Shrink(0)
			ui.Text(c, activeTitle).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})
		if hdr.Clicked() {
			a.ai.planExpanded = !a.ai.planExpanded
		}

		if a.ai.planExpanded {
			ui.Column(c).FillWidth().Padding(2, 10, 6, 18).Gap(3).Children(func() {
				for idx, st := range steps {
					ui.Row(c.Key(fmt.Sprintf("ai-plan-st-%d", idx))).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						glyph := "○"
						col := p.TextDim
						txtCol := p.TextMuted
						switch st.Status {
						case "done":
							glyph = "✓"
							col = p.Success
							txtCol = p.TextDim
						case "in_progress":
							glyph = "●"
							col = p.AIViolet
							txtCol = p.Text
						case "failed":
							glyph = "✕"
							col = p.Error
							txtCol = p.Error
						}
						ui.Text(c, glyph).FontSize(10.5).Bold().TextColor(col).Width(12).Shrink(0)
						t := ui.Text(c, st.Title).FontSize(10.5).TextColor(txtCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if st.Status == "in_progress" {
							t.Bold()
						}
					})
				}
			})
		}
	})
}

func (a *App) aiFollowUpBar(c *ui.Context, p theme.Palette, sess ai.Session, suggestions []ai.FollowUpSuggestion) {
	ui.Row(c.Key("ai-followup-bar")).FillWidth().Padding(5, 8, 2, 8).Gap(4).Wrap().AlignItems(ui.Center).Children(func() {
		for idx, item := range suggestions {
			s := item
			chip := ui.Row(c.Key(fmt.Sprintf("ai-followup-%d", idx))).Height(22).Padding(0, 8).Gap(4).
				AlignItems(ui.Center).Radius(11).Cursor(ui.CursorPointer).
				Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).
				Tooltip(s.Prompt)
			if s.Source == "native" || s.SwitchToAgent {
				chip.Background(p.AIViolet.Alpha(0.10)).BorderColor(p.AIViolet.Alpha(0.32))
			}
			if chip.Hovered() {
				chip.Background(p.AIViolet.Alpha(0.20)).BorderColor(p.AIViolet.Alpha(0.5))
			}
			chip.Children(func() {
				icCol := p.TextMuted
				if s.Source == "native" || s.SwitchToAgent {
					icCol = p.AIViolet
				}
				theme.DrawIcon(c, theme.IconAI, 9.5, icCol)
				ui.Text(c, s.Label).FontSize(10.5).TextColor(p.Text).SingleLine()
			})
			if chip.Clicked() {
				a.acceptAIFollowUp(sess, s, true)
			}
		}
	})
}

func (a *App) aiComposerView(c *ui.Context, p theme.Palette, sess ai.Session, running, hasPending bool, caps ai.BackendCapabilities, suggestions []ai.FollowUpSuggestion) {
	// Auto-trigger `/` Slash Command Palette and `@` Context Picker as the user types!
	if a.ai.input != a.ai.lastObservedInput {
		a.ai.lastObservedInput = a.ai.input
		if a.ai.input != a.ai.dismissedInlinePop {
			a.ai.dismissedInlinePop = ""
			if strings.HasPrefix(a.ai.input, "/") && !strings.ContainsAny(a.ai.input, " \t\n\r") {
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
		ui.Column(c.Key("ai-composer-card")).FillWidth().Radius(theme.RadiusBar).Background(p.GroupBg).
			BorderWidth(1).BorderColor(p.Border).Padding(6, 8).Gap(5).Children(func() {
			// Context chips row (removable)
			if len(a.ai.attachments) > 0 {
				ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
					for idx, att := range a.ai.attachments {
						isImg := att.Kind == "image"
						tint := p.AIViolet
						if isImg {
							tint = p.Accent
						}
						chip := ui.Row(c.Key(fmt.Sprintf("ai-chip-%d-%s", idx, att.Label))).Height(20).
							Padding(0, 6).Gap(4).AlignItems(ui.Center).Radius(4).
							Background(tint.Alpha(0.13)).BorderWidth(1).BorderColor(tint.Alpha(0.28))
						chip.Children(func() {
							if isImg {
								theme.DrawIcon(c, theme.IconPhoto, 10, tint)
								ui.Text(c, att.Label).FontSize(10.5).TextColor(tint).SingleLine()
							} else {
								ui.Text(c, "@"+att.Label).FontSize(10.5).TextColor(tint).SingleLine()
							}
							rm := ui.Row(c.Key(fmt.Sprintf("ai-chip-rm-%d", idx))).Width(13).Height(13).Center().Radius(3).Cursor(ui.CursorPointer)
							if rm.Hovered() {
								rm.Background(tint.Alpha(0.22))
							}
							rm.Children(func() { theme.DrawIcon(c, theme.IconClose, 8, tint) })
							if rm.Clicked() {
								a.ai.attachments = slices.Delete(a.ai.attachments, idx, idx+1)
							}
						})
					}
				})
			}

			// Multi-line prompt input: Enter sends, Shift+Enter inserts a newline.
			ui.Box(c).FillWidth().Height(62).Children(func() {
				ph := a.tr("输入任务，Enter 发送，⇧↵ 换行，`/` 命令，`@` 上下文…", "Type a task (Enter to send, ⇧↵ newline, / commands, @ context)…")
				if running {
					ph = a.tr("运行中，输入后按 Enter 加入排队补充（⇧↵ 换行）…", "Running—type a follow-up and press Enter to queue (⇧↵ newline)…")
				} else if !hasPending && len(suggestions) > 0 {
					ph = fmt.Sprintf(a.tr("💡 %s  (Tab 填入)", "💡 %s  (Tab to fill)"), suggestions[0].Prompt)
				}
				ta := ui.TextArea(c.Key("ai-composer-input"), &a.ai.input).Bind(&a.ai.composer).Fill().
					Background(ui.Transparent).BorderWidth(0).Placeholder(ph).
					OnTextKey(func(k ui.TextKey) bool {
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
						// Slash command palette navigation & execution.
						if a.ai.popover == "slash" && (k.Mods == 0 || (k.Mods == ui.Cmd && k.Key == ui.KeyEnter)) {
							allCmds := a.refreshAISlashCommands()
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
									a.ai.input = next
									a.ai.lastObservedInput = next
									a.ai.popover = ""
									k.SetText(next)
									return true
								case ui.KeyEnter:
									a.ai.input = cur
									a.ai.lastObservedInput = cur
									chosen := filtered[a.ai.slashIdx]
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
								return true
							}
							a.ai.input = cur
							a.ai.lastObservedInput = cur
							a.submitAIComposer()
							k.SetText(a.ai.input)
							return true
						}
						return false
					})

				// ⌘V / Ctrl+V with empty clipboard text automatically checks for a clipboard screenshot!
				if ta.Focused() && (a.win != nil || a.ai.clipboardImageReader != nil) &&
					c.Shortcut(ui.Cmd, ui.KeyV) && strings.TrimSpace(c.ReadClipboard()) == "" {
					a.pasteAIImageFromClipboard()
				}
			})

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

			ui.Row(c).FillWidth().Height(24).Gap(3).AlignItems(ui.Center).Children(func() {
				// / Slash Commands trigger
				slashBtn := ui.Row(c.Key("ai-slash-trigger")).Height(22).Padding(0, 5).Center().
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
				atBtn := ui.Row(c.Key("ai-at-trigger")).Height(22).Padding(0, 5).Center().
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

				// Image / Screenshot paste trigger
				imgBtn := ui.Row(c.Key("ai-img-attach")).Height(22).Padding(0, 5).Center().
					Radius(5).Cursor(ui.CursorPointer).Tooltip(a.tr("粘贴剪贴板截图（也可直接 ⌘V 粘贴或拖入图片）", "Paste Screenshot from Clipboard (or press ⌘V / drop image)"))
				if imgBtn.Hovered() {
					imgBtn.Background(p.Hover)
				}
				imgBtn.Children(func() {
					theme.DrawIcon(c, theme.IconPhoto, 11.5, p.TextMuted)
				})
				if imgBtn.Clicked() {
					if !a.pasteAIImageFromClipboard() {
						a.statusMsg = a.tr("剪贴板中未检测到图片，可截图后重试或通过 @ / 拖入图片文件", "No image in clipboard; capture a screenshot or attach via @ / drag-drop")
					}
				}

				// Unified Session Settings Pill: [Model · Effort · Permission/Plan ▾]
				modelDisp := shortModelDisplay(models, sess.Model)
				effortDisp := ""
				if len(efforts) > 0 && strings.TrimSpace(sess.Effort) != "" {
					effortDisp = sess.Effort
				}
				permDisp := permissionShortLabel(sess.Approval, a.cfg.Locale == "en")
				permCol := p.TextMuted
				if sess.Mode == ai.ModePlan {
					permDisp = "Plan"
					permCol = p.Accent
				} else if sess.Mode == ai.ModeAsk {
					permDisp = "Ask"
					permCol = p.TextMuted
				} else if sess.Approval == ai.ApprovalBypass {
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
					if sess.Approval == ai.ApprovalBypass || sess.Mode == ai.ModePlan {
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
					fastBtn := ui.Row(c.Key("ai-fast-toggle")).Height(22).Padding(0, 5).Gap(2).AlignItems(ui.Center).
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
						a.setAIFastMode(&sess, !fastOn)
					}
				}

				// Multi-root Scope selector (only when multi-root workspace is active!)
				if a.eng != nil && a.eng.IsMultiRoot() {
					scopeLabel := a.tr("全部", "All")
					if sess.ScopeRoot != "" {
						scopeLabel = sess.ScopeRoot
					}
					scBtn := ui.Row(c.Key("ai-scope-trigger")).Height(22).Padding(0, 5).Gap(3).AlignItems(ui.Center).
						Radius(5).Background(p.CardBg.Alpha(0.7)).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
					if scBtn.Hovered() {
						scBtn.Background(p.Hover)
					}
					scBtn.Children(func() {
						theme.DrawIcon(c, theme.IconFolder, 9.5, p.TextMuted)
						ui.Text(c, scopeLabel).FontSize(10).TextColor(p.TextMuted).SingleLine()
					})
					if scBtn.Clicked() {
						if a.ai.popover == "scope" {
							a.ai.popover = ""
						} else {
							a.ai.popover = "scope"
						}
					}
				}

				ui.Box(c).Grow(1)

				// Context Window Usage Meter (always visible, clickable for details & /compact)
				ctxUsed, ctxWin, ctxPct, ctxEst := aiSessionContextStats(sess)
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
				meter := ui.Row(c.Key("ai-ctx-meter")).Height(20).Padding(0, 6).Gap(4).AlignItems(ui.Center).
					Radius(4).Shrink(0).Cursor(ui.CursorPointer).Tooltip(ctxTip)
				if a.ai.popover == "context" {
					meter.Background(p.Selected).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.5))
				} else if critCtx {
					meter.Background(p.Error.Alpha(0.16)).BorderWidth(1).BorderColor(p.Error.Alpha(0.45))
				} else if highCtx {
					meter.Background(p.Warning.Alpha(0.16)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.45))
				} else if meter.Hovered() {
					meter.Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
				} else {
					meter.Background(p.CardBg.Alpha(0.75)).BorderWidth(1).BorderColor(p.Border.Alpha(0.7))
				}
				meter.Children(func() {
					barCol := p.AIViolet
					txtCol := p.TextMuted
					if critCtx {
						barCol = p.Error
						txtCol = p.Error
					} else if highCtx {
						barCol = p.Warning
						txtCol = p.Warning
					} else if ctxPct == 0 {
						txtCol = p.TextDim
					}
					const barW float32 = 16
					fillW := barW * float32(ctxPct) / 100.0
					if ctxPct > 0 && fillW < 2.5 {
						fillW = 2.5
					}
					ui.Box(c).Width(barW).Height(4.5).Radius(2.5).Background(p.Border).Clip().Shrink(0).Children(func() {
						if fillW > 0 {
							ui.Box(c).Width(fillW).Height(4.5).Radius(2.5).Background(barCol)
						}
					})
					t := ui.Text(c, ctxLabel).FontSize(9.5).TextColor(txtCol).SingleLine()
					if highCtx || critCtx {
						t.Bold()
					}
				})
				if meter.Clicked() {
					if a.ai.popover == "context" {
						a.ai.popover = ""
					} else {
						a.ai.popover = "context"
					}
				}
				if highCtx && !running && !hasPending {
					cmpBtn := ui.Row(c.Key("ai-ctx-compact")).Height(20).Padding(0, 5).Center().Radius(4).Shrink(0).
						Background(p.Warning.Alpha(0.18)).Cursor(ui.CursorPointer).
						Tooltip(a.tr("上下文接近上限，点击执行 /compact 压缩上下文", "Context nearing limit—click to run /compact"))
					if cmpBtn.Hovered() {
						cmpBtn.Background(p.Warning.Alpha(0.30))
					}
					cmpBtn.Children(func() {
						ui.Text(c, a.tr("压缩", "Compact")).FontSize(9.5).Bold().TextColor(p.Warning).SingleLine()
					})
					if cmpBtn.Clicked() {
						if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
							a.tryHandleSlashSubmit(rt.Session, "compact", "")
						}
					}
				}

				// Send / Queue / Stop button (Reviewer #3 & #7!)
				if hasPending {
					ui.Row(c.Key("ai-send-blocked")).Height(22).Padding(0, 8).Center().Radius(5).Shrink(0).Background(p.Hover).Children(func() {
						ui.Text(c, a.tr("先处理确认", "Resolve First")).FontSize(10.5).TextColor(p.TextDim).SingleLine()
					})
				} else if running {
					if strings.TrimSpace(a.ai.input) != "" {
						qBtn := ui.Row(c.Key("ai-queue-btn")).Height(22).Padding(0, 8).Center().Shrink(0).
							Radius(5).Background(p.AIViolet.Alpha(0.16)).Cursor(ui.CursorPointer)
						if qBtn.Hovered() {
							qBtn.Background(p.AIViolet.Alpha(0.28))
						}
						qBtn.Children(func() {
							ui.Text(c, a.tr("排队", "Queue")).FontSize(10.5).Bold().TextColor(p.AIViolet).SingleLine()
						})
						if qBtn.Clicked() {
							a.submitAIComposer()
						}
					}
					stopBtn := ui.Row(c.Key("ai-stop-btn")).Height(22).Padding(0, 8).Gap(4).Center().Shrink(0).
						Radius(5).Background(p.Error.Alpha(0.16)).BorderWidth(1).BorderColor(p.Error.Alpha(0.45)).Cursor(ui.CursorPointer)
					if stopBtn.Hovered() {
						stopBtn.Background(p.Error.Alpha(0.28))
					}
					stopBtn.Children(func() {
						theme.DrawIcon(c, theme.IconStop, 9.5, p.Error)
						ui.Text(c, a.tr("停止", "Stop")).FontSize(10.5).Bold().TextColor(p.Error).SingleLine()
					})
					if stopBtn.Clicked() {
						a.ai.mgr.Cancel(sess.ID)
						a.statusMsg = a.tr("已停止当前 AI 任务", "Stopped AI task")
					}
				} else {
					canSend := strings.TrimSpace(a.ai.input) != "" || len(a.ai.attachments) > 0
					sendBtn := ui.Row(c.Key("ai-send-btn")).Height(22).Padding(0, 10).Center().Shrink(0).
						Radius(5).Cursor(ui.CursorPointer)
					if canSend {
						sendBtn.Background(p.AIViolet)
						if sendBtn.Hovered() {
							sendBtn.Background(p.AIViolet.Alpha(0.86))
						}
					} else {
						sendBtn.Background(p.Hover)
					}
					sendBtn.Children(func() {
						fg := p.TextDim
						if canSend {
							fg = p.OnAccent
						}
						ui.Text(c, a.tr("发送", "Send")).FontSize(10.5).Bold().TextColor(fg).SingleLine()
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

func aiSessionContextStats(sess ai.Session) (used int, winSize int, pct int, estimated bool) {
	winSize = sess.ContextWindow
	if winSize <= 0 {
		winSize = ai.EstimateContextWindow(sess.Model)
	}
	if winSize <= 0 {
		winSize = 200_000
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
	if a.ai.sessionsDirty || a.ai.sessionsCache == nil {
		wsList := a.ai.mgr.Store().List(a.eng.RootDir(), "")
		a.ai.sessionsWSCount = len(wsList)
		if a.ai.sessionsScope == 0 {
			a.ai.sessionsCache = wsList
		} else {
			a.ai.sessionsCache = a.ai.mgr.Store().List("", "")
		}
		a.ai.sessionsDirty = false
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
							a.ai.sessionsDirty = true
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

func (a *App) aiSessionListRow(c *ui.Context, p theme.Palette, item ai.SessionSummary, isCurrent bool) {
	isOtherWS := !sameWorkspaceDir(item.WorkspaceRoot, a.eng.RootDir())
	isRunning := a.ai.mgr.IsRunning(item.ID)
	hasAppr := a.ai.mgr.PendingApproval(item.ID) != nil

	if a.ai.renamingID == item.ID {
		ui.Row(c.Key("ai-sren-"+item.ID)).FillWidth().Padding(4, 6).Gap(4).AlignItems(ui.Center).
			Radius(theme.RadiusRow).Background(p.Selected).Children(func() {
			inp := ui.TextInput(c.Key("ai-sren-inp-"+item.ID), &a.ai.renameInput).Grow(1).AutoFocus()
			if inp.Submitted() {
				_ = a.ai.mgr.RenameSession(item.WorkspaceRoot, item.ID, a.ai.renameInput)
				a.ai.renamingID = ""
				a.ai.sessionsDirty = true
			}
			if wincIconBtn(c, p, "ai-sren-ok-"+item.ID, theme.IconCheck, 20, true, false, a.tr("确认重命名", "Save title")) {
				_ = a.ai.mgr.RenameSession(item.WorkspaceRoot, item.ID, a.ai.renameInput)
				a.ai.renamingID = ""
				a.ai.sessionsDirty = true
			}
		})
		return
	}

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
			a.ai.sessionsDirty = true
		}
		if m.Item(a.tr("重命名", "Rename")).Chosen() {
			a.ai.renamingID = item.ID
			a.ai.renameInput = item.Title
		}
		if m.Item(a.tr("从此分支 (Fork)", "Fork Conversation")).Chosen() {
			if forked, err := a.ai.mgr.ForkSession(item.WorkspaceRoot, item.ID); err == nil && forked != nil {
				a.ai.activeID = forked.ID
				a.ai.forkNext = forked.CLISessionID != ""
				a.ai.popover = ""
				a.ai.sessionsDirty = true
				a.notifyToast(a.tr("已创建对话分支", "Conversation Forked"), forked.Title, "info")
			}
		}
		if m.Item(a.tr("导出为 Markdown (复制到剪贴板)", "Export Markdown to Clipboard")).Chosen() {
			if rt := a.ai.mgr.GetRuntime(item.WorkspaceRoot, item.ID); rt != nil && rt.Session != nil {
				a.pendingClipboard = ai.ExportMarkdown(rt.Session)
				a.statusMsg = a.tr("已将对话导出为 Markdown 到剪贴板", "Exported conversation Markdown to clipboard")
			}
		}
		m.Separator()
		if m.Item(a.tr("删除对话", "Delete Conversation")).Chosen() {
			_ = a.ai.mgr.DeleteSession(item.WorkspaceRoot, item.ID)
			if a.ai.activeID == item.ID {
				a.ai.activeID = ""
				a.ensureActiveAISession()
			}
			a.ai.sessionsDirty = true
		}
	})

	row.Children(func() {
		if isRunning {
			loading.Arc(c, loading.Options{Size: 11, Color: p.AIViolet})
		} else if hasAppr {
			ui.Box(c).Width(7).Height(7).Radius(3.5).Background(p.Warning).Shrink(0)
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
				_, _ = a.ai.mgr.TogglePinSession(item.WorkspaceRoot, item.ID)
				a.ai.sessionsDirty = true
			}

			delBtn := ui.Row(c.Key("ai-sdel-" + item.ID)).Width(20).Height(20).Center().Radius(4).Cursor(ui.CursorPointer)
			if delBtn.Hovered() {
				delBtn.Background(p.Error.Alpha(0.16))
			}
			delBtn.Children(func() {
				theme.DrawIcon(c, theme.IconClose, 9.5, p.TextMuted)
			})
			if delBtn.Clicked() {
				_ = a.ai.mgr.DeleteSession(item.WorkspaceRoot, item.ID)
				if a.ai.activeID == item.ID {
					a.ai.activeID = ""
					a.ensureActiveAISession()
				}
				a.ai.sessionsDirty = true
			}
		}
	})

	if row.Clicked() {
		a.openSavedAISession(item)
	}
}

func (a *App) openSavedAISession(item ai.SessionSummary) {
	if !sameWorkspaceDir(item.WorkspaceRoot, a.eng.RootDir()) {
		if info, err := os.Stat(item.WorkspaceRoot); err == nil && info.IsDir() {
			a.switchWorkspace(item.WorkspaceRoot)
		}
	}
	if rt := a.ai.mgr.GetRuntime(item.WorkspaceRoot, item.ID); rt != nil && rt.Session != nil {
		a.ai.activeID = rt.Session.ID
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
		a.cfg.AI.DefaultBackend = id
		a.persistSettings()
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
			if s.BackendID != id {
				s.CLISessionID = ""
			}
			s.BackendID = id
			s.BackendKind = kind
			s.Model = model
		})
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
										a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
											s.Effort = val
										})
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
							a.setAIFastMode(&sess, !fastOn)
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

						permRow := func(pol ai.ApprovalPolicy, col ui.Color, label, flagTag string) {
							active := sess.Approval == pol || (sess.Approval == "" && pol == ai.ApprovalReview)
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
				})
			})
		})
	})
}

func (a *App) aiSlashPopover(c *ui.Context, p theme.Palette, sess ai.Session) {
	allCmds := a.refreshAISlashCommands()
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

		ui.Column(c.Key("ai-slash-pop")).Absolute().Bottom(118).Left(8).Right(8).MaxHeight(320).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, 0.28)).Clip().Children(func() {
			ui.Row(c).FillWidth().Padding(7, 10).Gap(6).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, a.tr("斜杠命令 (/)", "Slash Commands (/)")).FontSize(11).Bold().TextColor(p.Text).Grow(1)
				ui.Text(c, a.tr("↑↓ 选择 · Tab 补全 · Enter 执行", "↑↓ Nav · Tab Complete · Enter Run")).FontSize(9.5).TextColor(p.TextDim)
			})

			ui.Scroll(c.Key("ai-slash-scroll")).Grow(1).FillWidth().MaxHeight(274).TrackScroll(&a.ai.slashScroll).Children(func() {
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
	// Instant IDE / mode / quick-task commands run directly when clicked!
	if item.Source == "builtin" {
		if rt := a.ai.mgr.GetRuntime(sess.WorkspaceRoot, sess.ID); rt != nil && rt.Session != nil {
			a.tryHandleSlashSubmit(rt.Session, item.Name, "")
			return
		}
	}
	// Custom .claude/commands, skills, or CLI commands populate `/name ` cleanly so user can add args or press ⌘↵!
	a.ai.input = "/" + item.Name + " "
	a.ai.lastObservedInput = a.ai.input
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
								a.ai.input = stripTrailingAtToken(a.ai.input)
								a.ai.lastObservedInput = a.ai.input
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
							if !a.pasteAIImageFromClipboard() {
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

func (a *App) aiScopePopover(c *ui.Context, p theme.Palette, sess ai.Session) {
	ui.Box(c.Key("ai-scope-backdrop")).Absolute().Fill().Children(func() {
		dim := ui.Box(c.Key("ai-scope-dismiss")).Absolute().Fill().Background(ui.RGBA(0, 0, 0, 0.12))
		if dim.Clicked() {
			a.ai.popover = ""
		}
		ui.Column(c.Key("ai-scope-pop")).Absolute().Bottom(42).Left(8).Width(220).
			Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
			BorderWidth(1).BorderColor(p.PopupBorder).Shadow(0, 8, 22, 0, ui.RGBA(0, 0, 0, 0.24)).Padding(6).Gap(2).Children(func() {
			ui.Text(c, a.tr("限定多根目录作用域", "MULTI-ROOT SCOPE")).FontSize(10).Bold().TextColor(p.TextDim).Padding(2, 6)
			opt := func(alias, label string) {
				active := sess.ScopeRoot == alias
				r := ui.Row(c.Key("ai-sc-"+alias)).FillWidth().Height(24).Padding(0, 8).Gap(6).
					AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
				if active {
					r.Background(p.AIViolet.Alpha(0.14))
				} else if r.Hovered() {
					r.Background(p.Hover)
				}
				r.Children(func() {
					theme.DrawIcon(c, theme.IconFolder, 11, p.TextMuted)
					ui.Text(c, label).FontSize(11).TextColor(p.Text).Grow(1).SingleLine()
					if active {
						theme.DrawIcon(c, theme.IconCheck, 10.5, p.AIViolet)
					}
				})
				if r.Clicked() {
					a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
						s.ScopeRoot = alias
					})
					a.ai.popover = ""
				}
			}
			opt("", a.tr("全部挂载根目录", "All Mounted Roots"))
			for _, rt := range a.eng.WorkspaceRoots() {
				opt(rt.Name, rt.Name)
			}
		})
	})
}

func (a *App) aiContextPopover(c *ui.Context, p theme.Palette, sess ai.Session, running, hasPending bool) {
	used, winSize, pct, estimated := aiSessionContextStats(sess)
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
				ui.Text(c, a.tr("旧历史会话按消息内容估算，继续对话后将更新为精确值。",
					"Estimated from saved messages; updates to exact usage on next turn.")).
					FontSize(9.5).TextColor(p.TextDim).Wrap()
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
				rules := a.projectRuleFiles()
				if len(rules) > 0 {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						theme.DrawIcon(c, theme.IconInfo, 11, p.TextMuted)
						ui.Text(c, strings.Join(rules, ", ")).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Success.Alpha(0.14)).Shrink(0).Children(func() {
							ui.Text(c, a.tr("项目规则", "Rules")).FontSize(9).TextColor(p.Success).SingleLine()
						})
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
