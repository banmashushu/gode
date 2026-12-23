package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/buildinfo"
	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gogen"
	"gode/internal/gotools"
	"gode/internal/keymap"
	"gode/internal/lsp"
	"gode/internal/mcpserver"
	"gode/internal/plugins"
	"gode/internal/theme"
)

type engineDiagnostic = engine.DiagnosticInfo

const (
	lspNavTimeout             = 45 * time.Second
	lspUsagesTimeout          = 45 * time.Second
	lspPeekTimeout            = 30 * time.Second
	lspWorkspaceSymbolTimeout = 20 * time.Second
	lspPrepareTimeout         = 20 * time.Second
	lspRefactorTimeout        = 45 * time.Second
	lspFormatTimeout          = 15 * time.Second
)

type editorTab struct {
	surface                *fileEditor
	editorChosen           bool
	editorRecovery         *engine.EditorRecovery
	doc                    *engine.Document
	editor                 *editor.State
	diff                   *editor.DiffState
	lastVersion            uint64
	outline                []engine.SymbolEntry
	outlineVersion         uint64
	outlineLoaded          bool
	outlineLoading         bool
	outlineSeq             uint64
	outlinePendingVer      uint64
	appliedInlays          []editor.Inlay
	appliedInlaysInit      bool
	appliedDiags           []editor.Diagnostic
	appliedDiagsVer        uint64
	appliedDiagsInit       bool
	editorCfg              engine.EditorConfig
	editorCfgGen           uint64
	editorCfgLoaded        bool
	supportsCodeLensVer    uint64
	supportsCodeLensVal    bool
	supportsCodeLensInit   bool
	headLoaded             bool
	compOpen               bool
	compSeenThisTick       bool
	compSelLabel           string
	compSelDetail          string
	compVer                uint64
	lspInlays              []editor.Inlay
	lspInlaysVer           uint64
	lspInlaysLoading       bool
	sigHelp                *engine.SignatureHelpInfo
	sigHelpOff             int
	sigHelpVer             uint64
	blocksVer              uint64
	blocksDark             bool
	blocksEnabled          bool
	docHighlights          []engine.HighlightSpan
	docHighlightKey        string
	docHighlightPendingKey string
	docHighlightSeq        uint64
	docHighlightTimer      *time.Timer
	codeLenses             []engine.CodeLensInfo
	codeLensVer            uint64
	codeLensLoading        bool
	codeLensSeq            uint64
	inlineDbgCacheKey      string
	inlineDbgLines         []engine.InlineDebugLine
	ifaceMarks             map[int]engine.IfaceGutterMark
	ifaceMarksVer          uint64
	ifaceMarksVisKey       string
	ifaceMarksSeq          uint64
	ifaceMarksTimer        *time.Timer
	ifaceMarksCancel       context.CancelFunc
}

type flameHitRect struct {
	Rect  ui.Rect
	Node  *gotools.FlameNode
	Depth int
}

type navEntry struct {
	absPath string
	line    int
	col     int
}

type lspMsgReqReply struct {
	action string
	ok     bool
}

type diffTabKind int

const (
	diffTabFile diffTabKind = iota
	diffTabAllChanges
	diffTabStash
	diffTabCompare
	diffTabCompareRefs
	diffTabCommitFile
	diffTabCommit
)

type diffTab struct {
	Key            string
	Kind           diffTabKind
	Title          string
	RelPath        string
	OldPath        string
	Staged         bool
	StashRef       string
	CompareBase    string
	CompareTarget  string
	CommitSHA      string
	CommitShort    string
	ParentSHA      string
	ParentShort    string
	CommitSubject  string
	Result         *git.FileDiffResult
	MultiFiles     []git.FileDiffData
	FocusHunk      int
	FocusFile      int
	ExpandedGaps   map[string]bool
	SelectedLines  map[string]map[int]bool
	PatchMode      bool              // false = IDEA live-editable editor.DiffView (working-tree file diff); true = Bezier per-line checkbox / Blame view
	EditForceShow  bool              // true when user explicitly opens editable diff even at 0 hunks
	EditDiff       *editor.DiffState // live side-by-side / inline editable diff state backed by EditDoc.Buffer
	EditDoc        *engine.Document  // shared workspace Document for right-hand live editing
	EditLastVer    uint64            // last observed EditDoc.Buffer.Version() for LSP/auto-save sync
	EditBaseText   string            // cached base content (Index/HEAD) for EditDiff.Old
	EditBaseLoaded bool
	EditBaseSource string // "index", "head", or "empty"
	Loading        bool
	Err            string
	loadSeq        uint64
}

// App drives the Winc-Island MyGo native GUI backed by a live engine.Engine.
type App struct {
	eng                 *engine.Engine
	mcpLabel            string
	mcpGateway          *mcpserver.Gateway
	mcpClients          []mcpserver.ClientStatus
	mcpClientsCheckedAt time.Time
	mcpLogSourceFilter  string // "", "external", "builtin"
	mcpHomeDirOverride  string // optional test seam for client config detection/install
	extMCP              externalMCPSettingsUI
	onWorkspaceSwitch   func(*engine.Engine)
	onOpenNewWindow     func(string)
	onWindowClosed      func()
	onInstallCLI        func() (string, error)

	cfgPath                 string
	cfg                     config.Settings
	cfgBase                 config.Baseline // cfg as last loaded or saved; see saveSettings
	bindings                []keymap.Binding
	editorBindingsGen       uint64
	editorBindingsCachedGen uint64
	editorBindingsSig       string
	cachedEditorBindings    []editor.Binding
	editorConfigGen         uint64
	splitAppliedDiags       []editor.Diagnostic
	splitAppliedDiagsVer    uint64
	splitAppliedDiagsAbs    string
	splitAppliedDiagsInit   bool

	win                    *mygo.Window
	initialWindowSize      mygo.Size
	files                  []engine.FileEntry
	filePathsVersion       uint64
	workspaceDirs          []string
	openOrder              []string // ordered clean absPaths shown in the top tab strip
	tabMRU                 []string // MRU order for ⌃Tab switcher
	recentFiles            []string // GoLand ⌘E persistent recent files (includes closed files, max 30)
	activeAbs              string   // active tab's clean absPath
	provisionalAbs         string   // Winc-style preview tab slot (italic; replaced on next single-click)
	diffTabs               []*diffTab
	activeDiffKey          string   // non-empty when an independent Diff Tab is active in the Editor Island
	splitOpen              bool     // Winc side-by-side Split Editor open
	splitWidth             float32  // left pane width when split is open
	splitAbs               string   // file shown in right split pane
	splitOpenOrder         []string // right split pane's own multi-tab list
	splitEditor            *editor.State
	tabs                   map[string]*editorTab
	expandedDirs           map[string]bool
	treeFilter             string
	treeFilterOpen         bool
	treeScroll             ui.ScrollState
	treeSelectedDir        string
	treeSelected           map[string]bool // multi-selected slash-normalized relative paths (files & folders)
	treeAnchorRel          string          // anchor row relPath for Shift range selection
	treeFocusedRel         string          // focused cursor row relPath for keyboard tree navigation
	pendingTreeReveal      string
	pendingTreeFocusScroll string
	suppressAutoFocusAbs   string
	pendingFocusEditorAbs  string
	treeDeleteConfirm      bool
	treeDeleteTargets      []string
	treeEditMode           string // "", "new_file", "new_folder", "rename"
	treeEditTarget         string
	treeEditValue          string
	treeEditErr            string
	fileTreeSortByModTime  bool
	fileTreeCompactFolders bool
	tabListMenuOpen        bool
	minimapDragging        bool
	lastSyncedTheme        theme.ID

	// Winc Island layout state
	showSidebar     bool
	sidebarTab      int // Files, Search, Changes, Dependencies, Plugin Center
	navigation      pluginNavigation
	sidebarWidth    float32
	draggingSidebar bool
	outlineOpen     bool
	outlineScroll   ui.ScrollState
	showBottom      bool
	panelMax        bool
	bottomHeight    float32
	draggingBottom  bool
	rightPanelW     float32
	draggingRight   bool
	bottomTab       int
	showGitLog      bool
	gitLogHeight    float32
	draggingGitLog  bool
	gitLogMax       bool
	gitLogDetailW   float32
	gitLogBranchW   float32
	page            int // 0 = Editor, 1 = Changes (Diff)
	diffLayout      int // 0 = Split, 1 = Unified

	// Overlays & modals
	quickOpen              bool
	quickQuery             string
	quickSelIdx            int
	cmdPaletteOpen         bool
	cmdPaletteQuery        string
	cmdPaletteIdx          int
	symbolPickerOpen       bool
	symbolPickerQuery      string
	symbolPickerIdx        int
	symbolPickerScroll     ui.ScrollState
	symbolPickerCacheAbs   string
	symbolPickerCacheVer   uint64
	symbolPickerCacheQuery string
	symbolPickerCacheItems []engine.SymbolEntry
	findBarOpen            bool
	findReplaceOpen        bool
	findQuery              string
	findReplaceText        string
	findCase               bool
	findRegex              bool
	findMatchIdx           int
	renameOpen             bool
	renameDoc              *engine.Document
	renameOffset           int
	renameOldName          string
	renameNewName          string
	renameLoading          bool
	renameErr              string
	renameSyncTags         bool
	renameHasStructTag     bool
	renameSeq              uint64
	renameTagTargetAbs     string
	renameTagTargetOffset  int
	renameTagTargetSrc     []byte
	genModalOpen           bool
	genModalStep           string // "menu", "constructor", "interface", "table_test", "struct_tags"
	genDoc                 *engine.Document
	genOffset              int
	genAnchor              popupAnchor
	genStruct              *gogen.StructInfo
	genFunc                *gogen.FuncInfo
	genStructFallback      bool
	genFuncFallback        bool
	genCtorFields          map[string]bool
	genCtorPointer         bool
	genIfaceQuery          string
	genIfaceItems          []engine.SymbolEntry
	genIfaceLoading        bool
	genIfaceErr            string
	genIfaceSelIdx         int
	genIfacePointer        bool
	genIfaceSeq            uint64
	genTestTestify         bool
	genTagKeys             map[string]bool
	genTagCase             string // "snake", "camel", "pascal"
	genTagOmitEmpty        bool
	genTagOmitZero         bool
	genTagOverwrite        bool
	genTagGo124Plus        bool
	quickFixOpen           bool
	quickFixItems          []engine.CodeActionInfo
	quickFixSelIdx         int
	quickFixLoading        bool
	quickFixErr            string
	projectPickerOpen      bool
	clearRecentsOpen       bool
	dirtyCloseOpen         bool
	dirtyCloseAbs          string
	gotoLineOpen           bool
	gotoLineInput          string
	aiReviewOpen           bool
	wsSymbolsOpen          bool
	wsSymbolsQuery         string
	wsSymbolsItems         []engine.SymbolEntry
	wsSymbolsIdx           int
	wsSymbolsLoading       bool
	wsSymbolsErr           string
	bookmarks              []bookmarkEntry
	bookmarksOpen          bool
	attachPIDInput         string
	mediaCache             map[string]*mediaAsset
	svgSourceMode          bool
	mdPreviewMode          int // 0=Source, 1=Preview, 2=Split
	gutterRunMenuOpen      bool
	gutterRunTarget        gutterRunnable
	runConfigs             config.RunConfigStore
	runConfigOpen          bool
	runConfigSelIdx        int
	recentFilesOpen        bool
	recentFilesQuery       string
	recentFilesIdx         int
	peekDefOpen            bool
	peekDefLoading         bool
	peekDefTitle           string
	peekDefPath            string
	peekDefRelPath         string
	peekDefLine            int
	peekDefLines           []string
	peekDefErr             string
	peekDefSeq             uint64
	peekDefCancel          context.CancelFunc
	peekDefKey             navRequestKey
	searchDialogOpen       bool
	searchReplaceOpen      bool
	searchQuery            string
	searchReplaceText      string
	searchMask             string
	searchCase             bool
	searchRegex            bool
	searchWholeWord        bool
	searchTreeMode         bool
	searchResults          []engine.SearchMatch
	searchSelIdx           int
	searchRunning          bool
	searchErr              string
	searchSeq              uint64
	searchCancel           context.CancelFunc
	usagesOpen             bool
	usagesLoading          bool
	usagesSymbol           string
	usagesItems            []engine.UsageItem
	usagesDataSeq          uint64
	usagesSelIdx           int
	usagesFilter           string
	usagesQuery            string
	usagesErr              string
	usagesSeq              uint64
	usagesCancel           context.CancelFunc
	usagesScroll           ui.ScrollState
	usagesScrollToSel      bool
	usagesPanelScroll      ui.ScrollState
	usagesPanelHandle      ui.Handle
	usagesRowHandle        ui.Handle
	usagesListWidth        float32
	usagesDraggingSash     bool
	usagesCollapsed        map[string]bool
	usagesAnchor           popupAnchor
	usagesCache            usagesFilterCache
	usagePreviewCache      usagePreviewCache
	lastPointerX           float32
	lastPointerY           float32
	hasLastPointer         bool
	lastEditorRect         ui.Rect
	lastSplitEditorRect    ui.Rect
	tabSwitcherOpen        bool
	tabSwitchIdx           int
	settingsOpen           bool
	settingsPage           string
	settingsFilter         string
	discoveredKeymaps      []string
	ideaXMLPathInput       string
	ideaImportNote         string
	ideaImportErr          string
	editingActionID        string
	editingStrokeText      string
	lspCustomLang          string
	lspCustomCmd           string
	lspCustomArgs          string
	lspCustomExts          string
	lspCustomErr           string
	lspInstallMu           sync.Mutex
	lspInstalls            map[string]*lspInstallTask
	lspInstallFunc         func(context.Context, string, func(lsp.InstallProgress)) (*lsp.InstallResult, error)
	goplsRSSBytes          int64
	goplsProcCount         int
	goplsTotalRSSBytes     int64
	goplsTotalProcCount    int
	goplsActiveWinCount    int
	goplsRSSCheckedAt      time.Time
	goplsRSSFetching       bool
	winFocused             bool
	deferLSPUntilFocus     bool
	goplsBgTimer           *time.Timer
	goplsBgDeferredByDebug bool
	toolchainDebounceTimer *time.Timer
	toolchainDirty         bool
	lspScopeOpen           bool
	lspScopeDirs           []lspScopeDirEntry
	lspScopeSelected       map[string]bool
	lspExcludeInput        string
	lspExcludeSynced       bool
	themeImportErr         string
	themeImportNote        string
	newThemeNameInput      string
	pendingToasts          []ui.Toast
	toastDetail            *ui.Toast
	fileDragDropHover      bool

	// In-app update check & SHA256-verified self-updater state
	updateChecking      bool
	updateChecked       bool
	updateResult        buildinfo.UpdateResult
	updateErr           string
	updateDownloading   bool
	updateDLProgress    float32
	updateDLText        string
	updateNeedsRelaunch bool
	updateRelaunching   bool
	updateActionErr     string
	about               aboutUIState

	navChoices               []engine.NavChoice
	navChoicesDataSeq        uint64
	navChoicesOpen           bool
	navChoicesSymbol         string
	navChoicesParent         bool // true when results are parent interfaces of a concrete type/method
	navChoicesSource         engine.NavSource
	navChoicesFallbackReason string
	navChoicesSelIdx         int
	navChoicesFilter         string
	navChoicesQuery          string
	navChoicesScroll         ui.ScrollState
	navChoicesScrollToSel    bool
	navChoicesAnchor         popupAnchor
	navChoicesCache          navChoicesFilterCache
	navBack                  []navEntry
	navForward               []navEntry
	navigatingHistory        bool
	navSeq                   uint64
	navCancel                context.CancelFunc
	navPendingKey            navRequestKey
	navPendingAnchor         popupAnchor
	navPendingPhase          engine.NavPhase
	navPendingActionZh       string
	navPendingActionEn       string
	navPendingLabel          string
	navPendingVisible        bool
	navPendingTimer          *time.Timer
	navPendingDelay          time.Duration
	navAfterFunc             func(d time.Duration, fn func()) *time.Timer
	transientStatusMsg       string
	transientStatusSeq       uint64
	transientStatusTimer     *time.Timer
	transientStatusDelay     time.Duration
	navSmartDefFn            func(ctx context.Context, eng *engine.Engine, doc *engine.Document, offset int) (*engine.SmartNavResult, error)
	navRawDefFn              func(ctx context.Context, eng *engine.Engine, doc *engine.Document, offset int) (*engine.SmartNavResult, error)
	logsFilter               string
	lastEditLoc              *navEntry
	zenHidden                bool
	zenPrevSidebar           bool
	zenPrevBottom            bool
	zenPrevGitLog            bool
	statusMsg                string
	pendingClipboard         string

	// Multi-session embedded Ghostty terminals & Debug eval input
	termSessions            []*termSession
	activeTermID            int
	termSplitOpen           bool
	termSplitID             int
	termSearchOpen          bool
	termSearchQuery         string
	nextTermSeq             int
	evalInput               string
	evalOutput              string
	evalHistory             []evalHistoryItem
	selectedGoroutineID     int
	selectedFrameID         int
	expandedVars            map[int]bool
	varChildren             map[int][]dap.Variable
	debugVarModal           debugVarModalState
	smartStepOpen           bool
	smartStepTargets        []dap.StepInTarget
	breakpointsOpen         bool
	bpSelIdx                int
	bpCondInput             string
	bpHitCondInput          string
	bpLogMsgInput           string
	bpCondKey               string
	dbgWatchCollapsed       bool
	dbgWatchAddInput        string
	dbgWatchEditActive      bool
	dbgWatchEditIdx         int
	dbgWatchEditInput       string
	dbgEditVarKey           string
	dbgEditVarParentRef     int
	dbgEditVarName          string
	dbgEditVarInput         string
	dbgEditVarFocusPending  bool
	hierMode                string // "call" or "type"
	hierDirection           string // "incoming"|"outgoing"|"supertypes"|"subtypes"
	hierSymbol              string
	hierRoots               []engine.HierarchyNode
	hierExpanded            map[string]bool
	hierChildren            map[string][]engine.HierarchyNode
	hierLoadingKeys         map[string]bool
	hierSelectedKey         string
	hierSelectedNode        *engine.HierarchyNode
	hierLoading             bool
	hierErr                 string
	hierSeq                 uint64
	hierListScroll          ui.ScrollState
	hierListWidth           float32
	hierDraggingSash        bool
	lspMsgReqOpen           bool
	lspMsgReqTitle          string
	lspMsgReqType           int
	lspMsgReqActions        []string
	lspMsgReqReplyCh        chan lspMsgReqReply
	selRangeStack           []engine.SelectionSpan
	selRangeDocAbs          string
	selRangeDocVer          uint64
	selRangeBaseStart       int
	selRangeBaseEnd         int
	selRangeIdx             int
	selRangeSeq             uint64
	procPickerOpen          bool
	procPickerQuery         string
	procPickerLoading       bool
	procPickerErr           string
	procPickerItems         []dap.ProcessInfo
	procPickerSelIdx        int
	remoteAttachOpen        bool
	remoteAttachAddr        string
	remoteAttachSubPaths    string
	dbgShowSystemGoroutines bool
	dbgGoroutineSearch      string
	dbgGoroutineGrouped     bool
	dbgDumpOpen             bool
	dbgDumpTitle            string
	dbgDumpContent          string
	dbgDumpLoading          bool
	runConfigSubPathsInput  string
	runConfigSubPathsKey    string
	profViewTab             string // "flame", "top", "bench"
	profFlameSearch         string
	profFlameZoomPath       []string
	profFlameHovered        *gotools.FlameNode
	profFlameIcicle         bool
	profDiffBasePath        string
	profDiffGraph           *gotools.FlameGraph
	profDiffLoading         bool
	profDiffErr             string
	profCanvasHandle        ui.Handle
	profFlameHits           []flameHitRect
	benchPkgInput           string
	benchRegexInput         string
	benchCountInput         string
	benchLabelInput         string
	benchRunning            bool
	benchErr                string
	benchBaseID             string
	benchCurrID             string
	depsModules             []deps.ModuleDescriptor
	depsGraphs              map[string]*deps.DependencyGraph
	depsLoading             map[string]bool
	depsErrors              map[string]string
	depsDirectOnly          bool
	depsFilterQuery         string
	depsExpandedNodes       map[string]bool
	depsActiveProfiles      map[string]map[string]bool
	depsSkipTests           bool
	depsOffline             bool
	depsActionRunning       bool
	depsActionTitle         string
	depsActionOutput        string
	depsActionCancel        context.CancelFunc
	depsActionSeq           uint64
	depsSeq                 uint64
	depsUpdatingUpdates     bool
	depsCheckingVulns       bool
	depsScroll              ui.ScrollState
	extLibsExpanded         bool
	extLibsLoaded           bool
	extLibsLoading          bool
	extLibsSeq              uint64
	extLibsScroll           ui.ScrollState
	extLibsRoots            []deps.ExternalLibRoot
	extLibsNodeOpen         map[string]bool
	extLibsDirCache         map[string][]engine.ExternalDirEntry
	manifestDirtyPaths      map[string]bool
	lastDebugCfg            *dap.LaunchConfig
	lastDebugLabel          string
	lastDebugPausedPath     string
	lastDebugPausedLine     int
	debugSubTab             string // "debugger" | "console"
	debugSubTabSplit        bool
	debugSubTabManual       bool
	debugLastState          string
	debugSubTabStopPath     string
	debugSubTabStopLine     int
	debugConsoleQuery       string
	debugConsoleWrap        bool
	debugConsoleFollow      bool
	debugConsoleMounted     bool
	debugConsolePinBottom   bool
	debugConsolePrevY       float32
	debugConsoleScroll      ui.ScrollState
	debugConsoleHScroll     ui.ScrollState
	debugConsoleHandle      ui.Handle
	debugConsoleLastCount   int
	debugConsoleSeenCount   int
	debugConsoleFilterCache debugConsoleFilterCache
	debugPathCache          map[string]string
	discoveredMains         []string
	discoveredMainsRoot     string

	// Background explorer refresh (single-flight + coalescing), see requestFilesRefresh.
	filesRefreshMu      sync.Mutex
	filesRefreshRunning bool
	filesRefreshPending bool

	// Phase 4: Dedicated Tests tree, Profiler (pprof), and Passenger MCP Guard state
	testFilter         string
	testRace           bool
	testCoverage       bool
	testShowCovOverlay bool
	testRunning        bool
	testCancel         context.CancelFunc
	testStreamLine     string
	selectedTestKey    string
	profileKind        string
	selectedProfIdx    int
	permTickID         string

	// Phase 3: Full Git engine, Branch Tree, Branch/Worktree Picker, Bezier Diff, Blame & IDEA 3-Way Merge
	deferWorkspaceInit    bool // desktop startup, until the window can receive background results
	gitRepo               *git.Repo
	activeGitRoot         string
	pinnedGitRoot         string
	editingSplit          bool
	emptyProjectRoot      string
	gitRepoPickerOpen     bool
	gitOverviewCollapsed  bool
	gitStatesByRoot       map[string]gitRootState
	gitStatusByRoot       map[string]git.StatusSnapshot
	gitStatus             git.StatusSnapshot
	gitLocalBranches      []git.BranchInfo
	gitRemoteBranches     []git.BranchInfo
	gitTags               []string
	gitWorktrees          []git.WorktreeInfo
	gitCommits            []git.Commit
	gitSelectedSHA        string
	gitSelectedFiles      []git.CommitFile
	gitSelectedBranches   []string
	gitBranchFilter       string
	gitLogQuery           string
	gitLogAuthorFilter    string
	gitLogDateFilter      string
	gitLogPathFilter      string
	gitLogAuthors         []string
	gitLogHighlight       string // "", "not-in-head", "in-head", "off"
	gitLogIncludeUpstream bool
	gitBranchTreeQuery    string
	gitFilterRelTarget    string
	gitFilterRelAhead     int
	gitFilterRelBehind    int
	gitFilterRelValid     bool
	gitCompareTarget      string // non-empty => IDEA Branch Compare Mode (HEAD...target)
	gitCompareSide        string // "both", "incoming", "outgoing"
	gitCompareResult      *git.BranchCompareResult
	gitNumStatStaged      map[string]git.LineStat
	gitNumStatUnstaged    map[string]git.LineStat
	gitAIGenRunning       bool

	// Inline AI Edit (⌥⌘K) & Opt-in FIM Ghost Completion
	inlineAI              inlineAIState
	docComments           docCommentState
	fim                   fimGhostState
	gitWorktreesExpanded  bool
	gitStashesExpanded    bool
	gitCommitMsg          string
	gitAmend              bool
	branchTreeOpen        bool
	btCollapsed           map[string]bool
	branchPickerOpen      bool
	branchPickerQuery     string
	branchPickerSelected  string
	branchPickerSelRemote bool
	branchPickerCollapsed map[string]bool
	branchRenameOpen      bool
	branchRenameOld       string
	branchRenameNew       string
	newBranchOpen         bool
	newBranchIsWT         bool
	newBranchName         string
	newBranchBase         string
	newBranchCheckout     bool
	newBranchWTPath       string
	newBranchWTExisting   bool
	newBranchWTPathEdited bool
	newBranchWTPostAction string // "switch", "newwin", "none"

	// IDEA / Lazygit Advanced Git Modals
	gitPullModalOpen     bool
	gitPullModalTarget   string
	gitPullModalReason   string
	gitPullModalStrategy string // "merge", "rebase", "ff-only"
	gitPullModalRemember bool

	gitPushModalOpen    bool
	gitPushModalLoading bool
	gitPushModalBranch  string
	gitPushModalPreview *git.PushPreviewInfo
	gitPushModalErr     string
	gitPushForceLease   bool
	gitPushTags         bool
	gitPushSetUpstream  bool

	gitStashModalOpen  bool
	gitStashMsg        string
	gitStashUntracked  bool
	gitStashStagedOnly bool
	gitStashKeepIndex  bool

	gitStashBranchOpen bool
	gitStashBranchID   string
	gitStashBranchName string

	gitRewordOpen     bool
	gitRewordSHA      string
	gitRewordShortSHA string
	gitRewordMsg      string

	gitReflogOpen     bool
	gitReflogLoading  bool
	gitReflogErr      string
	gitReflogEntries  []git.ReflogEntry
	gitReflogQuery    string
	gitReflogSelected int

	gitPushPreviewSeq uint64
	gitReflogLoadSeq  uint64
	gitRefreshSeq     uint64

	gitUpstreamModalOpen bool
	gitUpstreamBranch    string
	gitUpstreamValue     string

	wtLockOpen           bool
	wtLockPath           string
	wtLockName           string
	wtLockReason         string
	wtMoveOpen           bool
	wtMoveSrcPath        string
	wtMoveName           string
	wtMoveDstPath        string
	wtRemoveOpen         bool
	wtRemovePath         string
	wtRemoveName         string
	wtRemoveBranch       string
	wtRemoveForce        bool
	wtRemoveDeleteBranch bool
	wtRemoveForceBranch  bool

	gitConfirmOpen     bool
	gitConfirmTitle    string
	gitConfirmBody     string
	gitConfirmBtnLabel string
	gitConfirmDanger   bool
	gitConfirmAction   func()
	gitDiffRelPath     string
	gitDiffStaged      bool
	gitDiffResult      *git.FileDiffResult
	gitDiffFocusHunk   int
	diffUndoStack      []diffUndoEntry
	diffRedoStack      []diffUndoEntry
	fsUndoSeq          uint64
	fsUndoStack        []fsUndoEntry
	fsRedoStack        []fsUndoEntry
	lastFSActionAt     time.Time
	lastTextUndoAt     time.Time
	pendingFocusTree   bool
	treeClipPaths      []string
	treeClipCut        bool
	closedTabs         []string
	gitBlameByFile     map[string][]git.BlameLine
	gitBlameLoading    map[string]bool
	conflictsModalOpen bool
	cfSelectedRel      string
	ideaMergeOpen      bool
	ideaMergeRelPath   string
	ideaMergeFile      *git.MergeFile
	ideaMergeInitial   []git.MergeHunk
	ideaMergeUndo      [][]git.MergeHunk
	ideaMergeErr       string
	ideaMergeFocusIdx  int

	syncMu                sync.Mutex
	engMu                 sync.RWMutex
	winMu                 sync.RWMutex
	winClosed             atomic.Bool
	hasLiveWindow         atomic.Bool
	testPostUIHook        func(func())
	startupUpdateTimer    *time.Timer
	syncTimers            map[string]*time.Timer
	autoSaveTimers        map[string]*time.Timer
	tabBarScroll          ui.ScrollState
	tabStripHandle        ui.Handle
	lastTabStripW         float32
	lastScrolledTabKey    string
	lastTabBarOverflow    bool
	lastQuickQuery        string
	formatterCustomInputs map[string]string
	rootHandle            ui.Handle
	ai                    aiUIState
	agents                agentsUIState
	schedules             *workspaceSchedules
	scheduleImport        scheduleImportState
	plugins               pluginUIState
	pr                    prUIState
}

// NewApp constructs a configured App ready for either live execution via Run or
// headless deterministic UI testing via ui.NewTester.
func NewApp(eng *engine.Engine, mcpLabel, cfgPath string) *App {
	return newApp(eng, mcpLabel, cfgPath, false)
}

func newApp(eng *engine.Engine, mcpLabel, cfgPath string, asyncInit bool) *App {
	return newAppWithOptions(eng, mcpLabel, cfgPath, asyncInit, false)
}

func newAppWithOptions(eng *engine.Engine, mcpLabel, cfgPath string, asyncInit, restoredBg bool) *App {
	cfg, cfgBase := config.LoadWithBaseline(cfgPath)
	diffLayout := 0
	if cfg.DiffStyle == "unified" || cfg.DiffStyle == "inline" {
		diffLayout = 1
	}
	SetUILocale(cfg.Locale)
	a := &App{
		eng:                   eng,
		mcpLabel:              mcpLabel,
		cfgPath:               cfgPath,
		cfg:                   cfg,
		cfgBase:               cfgBase,
		initialWindowSize:     mygo.Size{Width: 1420, Height: 900},
		lastSyncedTheme:       cfg.Theme,
		bindings:              keymap.Resolve(cfg.KeymapPreset, cfg.KeymapOverrides),
		tabs:                  make(map[string]*editorTab),
		expandedDirs:          make(map[string]bool),
		treeSelected:          make(map[string]bool),
		showSidebar:           true,
		sidebarWidth:          theme.SidebarDefaultW,
		splitWidth:            540,
		outlineOpen:           false,
		showBottom:            false,
		bottomHeight:          theme.PanelDefaultH,
		rightPanelW:           theme.PanelRightDockW,
		bottomTab:             bottomTerminal,
		gitLogHeight:          330,
		gitLogDetailW:         320,
		gitLogBranchW:         212,
		diffLayout:            diffLayout,
		mdPreviewMode:         cfg.EffectiveMarkdownMode(),
		settingsPage:          "general",
		searchMask:            "",
		deferWorkspaceInit:    asyncInit,
		activeGitRoot:         eng.RootDir(),
		gitStatusByRoot:       make(map[string]git.StatusSnapshot),
		gitBranchFilter:       "ALL",
		branchTreeOpen:        true,
		btCollapsed:           make(map[string]bool),
		gitBlameByFile:        make(map[string][]git.BlameLine),
		gitBlameLoading:       make(map[string]bool),
		gitNumStatStaged:      make(map[string]git.LineStat),
		gitNumStatUnstaged:    make(map[string]git.LineStat),
		gitWorktreesExpanded:  false,
		gitStashesExpanded:    false,
		expandedVars:          make(map[int]bool),
		varChildren:           make(map[int][]dap.Variable),
		testFilter:            "all",
		profileKind:           "cpu",
		winFocused:            !restoredBg,
		deferLSPUntilFocus:    restoredBg,
		debugConsoleFollow:    true,
		syncTimers:            make(map[string]*time.Timer),
		autoSaveTimers:        make(map[string]*time.Timer),
		formatterCustomInputs: make(map[string]string),
	}
	eng.SetGUIAttached(true)
	eng.SetMCPPolicy(cfg.MCPMode, false)
	eng.ConfigureLSPs(cfg.BuildLSPConfigsForWorkspace(eng.RootDir()))
	a.registerLSPWindowHandlers(eng)
	a.syncDepsToolchainEnv()
	a.applyFormatterConfig(eng)
	// Resolve the saved conversation directly. Only scan history when it
	// is missing, including workspaces restored without any editor tabs.
	var sess *config.WorkspaceSession
	if cfgPath == config.DefaultPath() {
		sess = config.LoadSession(eng.RootDir())
		if sess != nil {
			a.ai.activeID = sess.ActiveAISessionID
		}
	}
	a.initAI()
	a.ai.onInspectDelegation = a.openDelegationChildCenterTab
	var hubUnsubPtr atomic.Pointer[func()]
	var hubRedrawPending atomic.Bool
	unsub := a.appHub().Subscribe(func() {
		if a.winClosed.Load() {
			if fn := hubUnsubPtr.Load(); fn != nil && *fn != nil {
				(*fn)()
			}
			return
		}
		if m := a.ai.mgrAtomic.Load(); m != nil && m.IsClosed() {
			if fn := hubUnsubPtr.Load(); fn != nil && *fn != nil {
				(*fn)()
			}
			return
		}
		if hubRedrawPending.CompareAndSwap(false, true) {
			a.postUI(func() {
				hubRedrawPending.Store(false)
			})
		}
	})
	hubUnsubPtr.Store(&unsub)
	a.agents.hubUnsub = unsub
	a.initPlugins()
	config.RecordRecentWorkspace(&a.cfg, eng.RootDir())
	_ = a.saveSettings()
	if cfgPath == config.DefaultPath() {
		a.runConfigs = config.LoadRunConfigs(eng.RootDir())
	}
	if !asyncInit {
		a.gitRepo = git.NewRepo(eng.RootDir())
		a.refreshFiles()
		a.refreshGit()
	}
	restored := a.restoreSession(sess)
	if cfgPath == config.DefaultPath() {
		cpPath := config.AICheckpointPath(eng.RootDir())
		eng.SetCheckpointStorePath(cpPath)
		_ = eng.LoadCheckpointState()
		go config.PruneStaleAICheckpointFiles(cpPath, 30*24*time.Hour)
	}
	if !asyncInit && !restored {
		if initial := pickInitialFile(a.files); initial != "" {
			a.openFileTab(initial)
		}
	}
	if a.gitRepo == nil {
		a.gitRepo = git.NewRepo(a.activeGitRoot)
	}
	// Run dependency module detection after restoreSession() so secondary
	// workspace roots restored from sess.ExtraRoots are included at startup.
	a.refreshDepsModules(false)
	return a
}

func (a *App) restoreSession(sess *config.WorkspaceSession) bool {
	a.restorePluginNavigation(sess)
	a.restoreEditorDefaults(sess)
	if sess == nil {
		return false
	}
	// Retain only the dimensions so window creation need not decode the
	// entire Hot Exit session (including unsaved buffers) a second time.
	if a.cfg.RememberWindowBounds {
		if sess.WindowWidth >= 900 && sess.WindowWidth <= 3840 {
			a.initialWindowSize.Width = int(sess.WindowWidth)
		}
		if sess.WindowHeight >= 600 && sess.WindowHeight <= 2160 {
			a.initialWindowSize.Height = int(sess.WindowHeight)
		}
	}
	// Restore any attached multi-root workspace folders first so saved cross-root
	// open tabs and split tabs resolve cleanly.
	restoredExtra := false
	for _, extraDir := range sess.ExtraRoots {
		extraDir = strings.TrimSpace(extraDir)
		if extraDir == "" {
			continue
		}
		if info, err := os.Stat(extraDir); err == nil && info.IsDir() {
			if root, added, addErr := a.eng.AddWorkspaceRoot(extraDir); addErr == nil && added {
				a.expandedDirs[root.Name] = true
				restoredExtra = true
			}
		}
	}
	if restoredExtra {
		a.syncPluginConfigSnapshot()
	}
	if a.eng.IsMultiRoot() {
		for _, r := range a.eng.WorkspaceRoots() {
			a.expandedDirs[r.Name] = true
			if sess.PinnedGitRoot != "" && r.Dir == sess.PinnedGitRoot {
				a.pinnedGitRoot = r.Dir
				a.setActiveGitRoot(r.Dir)
			}
		}
		if restoredExtra && !a.deferWorkspaceInit {
			a.refreshFiles()
			a.refreshGit()
			a.updateWindowWorkspaceTitle()
		}
	}
	// Restore persisted debug breakpoints, mute state, exception filters, and watch expressions.
	a.eng.RestoreDebugSession(sess.DebugBreakpoints, sess.DebugBreakpointsMuted, sess.DebugExceptionFilters, sess.DebugWatches)
	if len(sess.OpenFiles) == 0 {
		return false
	}
	if sess.SidebarWidth >= 180 && sess.SidebarWidth <= 480 {
		a.sidebarWidth = sess.SidebarWidth
	}
	if sess.TerminalHeight >= 140 && sess.TerminalHeight <= 560 {
		a.bottomHeight = sess.TerminalHeight
	}
	if sess.GitLogHeight >= 180 && sess.GitLogHeight <= 620 {
		a.gitLogHeight = sess.GitLogHeight
	}
	if sess.ShowSidebar != nil {
		a.showSidebar = *sess.ShowSidebar
	}
	if sess.ShowBottom != nil {
		a.showBottom = *sess.ShowBottom
	} else if sess.TerminalOpen {
		a.showBottom = true
	}
	a.showGitLog = sess.GitLogOpen
	a.bottomTab = sess.BottomTab
	if a.showBottom && a.showGitLog && !a.cfg.PanelDockRight {
		a.showBottom = false
	}
	if sess.ShowAI != nil {
		a.ai.show = *sess.ShowAI
	}
	if sess.AIWidth >= aiSidebarMinW && sess.AIWidth <= aiSidebarMaxW {
		a.ai.width = sess.AIWidth
	}
	resolveSaved := func(rel string) string {
		if abs, _, err := a.eng.ResolvePath(rel); err == nil && abs != "" {
			return abs
		}
		return filepath.Clean(filepath.Join(a.eng.RootDir(), filepath.FromSlash(rel)))
	}

	openedAny := false
	restoredUnsaved := 0
	for _, rel := range sess.OpenFiles {
		abs := resolveSaved(rel)
		if _, err := os.Stat(abs); err != nil {
			continue
		}
		if tab, err := a.ensureTabDeferredLSP(abs); err == nil {
			if !slices.Contains(a.openOrder, tab.doc.AbsPath) {
				a.openOrder = append(a.openOrder, tab.doc.AbsPath)
			}
			if a.cfg.HotExit && len(sess.UnsavedBuffers) > 0 {
				if unsaved, ok := sess.UnsavedBuffers[rel]; ok && unsaved != tab.doc.Buffer.String() {
					tab.doc.Buffer.Edit(editor.Edit{Start: 0, End: tab.doc.Buffer.Len(), Text: unsaved})
					restoredUnsaved++
				}
			}
			if cur, ok := sess.Cursors[rel]; ok && (cur.Line > 0 || cur.Col > 0) {
				tab.editor.GoTo(editor.Pos{Line: cur.Line, Col: cur.Col})
			}
			openedAny = true
		}
	}
	if !openedAny {
		return false
	}
	if len(sess.SplitRightTabs) > 0 {
		for _, rel := range sess.SplitRightTabs {
			abs := resolveSaved(rel)
			if _, err := os.Stat(abs); err == nil {
				a.openInSplit(abs)
			}
		}
		if sess.ActiveSplitTab != "" {
			abs := resolveSaved(sess.ActiveSplitTab)
			if _, err := os.Stat(abs); err == nil {
				a.openInSplit(abs)
			}
		}
	}
	if restoredUnsaved > 0 {
		a.notifyToast(
			a.tr("已恢复未保存修改 (Hot Exit)", "Restored Unsaved Buffers (Hot Exit)"),
			fmt.Sprintf(a.tr("已自动恢复 %d 个文件的未保存内容", "Restored %d unsaved file(s)"), restoredUnsaved),
			"info",
		)
	}
	if sess.ActiveFile != "" {
		abs := resolveSaved(sess.ActiveFile)
		if slices.Contains(a.openOrder, abs) {
			a.activeAbs = abs
		}
	}
	for _, rel := range sess.RecentFiles {
		abs := resolveSaved(rel)
		if _, err := os.Stat(abs); err == nil && !slices.Contains(a.recentFiles, abs) {
			a.recentFiles = append(a.recentFiles, abs)
		}
	}
	if a.activeAbs == "" && len(a.openOrder) > 0 {
		a.activeAbs = a.openOrder[0]
	}
	if a.activeAbs != "" {
		a.recordTabVisit(a.activeAbs)
	} else {
		a.syncLSPHotTabs()
	}
	return true
}

func (a *App) saveSession() {
	if a.cfgPath != config.DefaultPath() {
		return
	}
	showSB := a.showSidebar
	showBot := a.showBottom
	showAI := a.ai.show
	dbgWatches, _ := a.eng.DebugWatches(context.Background())
	sess := config.WorkspaceSession{
		EditorDefaults:        a.plugins.editorDefaults,
		ExtraRoots:            a.eng.ExtraRootDirs(),
		PinnedGitRoot:         a.pinnedGitRoot,
		Cursors:               make(map[string]config.CursorPos, len(a.openOrder)),
		SidebarWidth:          a.sidebarWidth,
		SidebarPins:           append([]config.PluginShortcut{}, a.navigation.pins...),
		RecentPluginTools:     a.navigation.recent,
		TerminalHeight:        a.bottomHeight,
		GitLogHeight:          a.gitLogHeight,
		GitLogOpen:            a.showGitLog,
		TerminalOpen:          a.showBottom && a.bottomTab == bottomTerminal,
		TerminalDockedRight:   a.cfg.PanelDockRight,
		ShowSidebar:           &showSB,
		ShowBottom:            &showBot,
		BottomTab:             a.bottomTab,
		ShowAI:                &showAI,
		AIWidth:               a.ai.width,
		ActiveAISessionID:     a.savedChatID(),
		DebugWatches:          dbgWatches,
		DebugBreakpoints:      a.eng.ExportSavedBreakpoints(),
		DebugBreakpointsMuted: a.eng.BreakpointsMuted(),
		DebugExceptionFilters: a.eng.ExceptionBreakFilters(),
	}
	if a.cfg.HotExit {
		sess.UnsavedBuffers = make(map[string]string)
	}
	for _, abs := range a.openOrder {
		if strings.HasPrefix(abs, reviewReadOnlyURIPrefix) {
			continue
		}
		if tab, ok := a.tabs[abs]; ok && tab.doc != nil {
			rel := a.eng.VirtualRelPath(abs)
			if strings.HasPrefix(rel, "..") {
				continue
			}
			sess.OpenFiles = append(sess.OpenFiles, rel)
			pos := tab.editor.CursorPos()
			sess.Cursors[rel] = config.CursorPos{Line: pos.Line, Col: pos.Col}
			if abs == a.activeAbs {
				sess.ActiveFile = rel
			}
			if a.cfg.HotExit && tab.doc.Buffer.Modified() && !tab.doc.Meta().LargeFile && !tab.doc.Meta().BinaryFile {
				sess.UnsavedBuffers[rel] = tab.doc.Buffer.String()
			}
		}
	}
	if a.splitOpen && len(a.splitOpenOrder) > 0 {
		for _, abs := range a.splitOpenOrder {
			if strings.HasPrefix(abs, reviewReadOnlyURIPrefix) {
				continue
			}
			rel := a.eng.VirtualRelPath(abs)
			if !strings.HasPrefix(rel, "..") {
				sess.SplitRightTabs = append(sess.SplitRightTabs, rel)
				if abs == a.splitAbs {
					sess.ActiveSplitTab = rel
				}
			}
		}
	}
	for _, abs := range a.recentFiles {
		if strings.HasPrefix(abs, reviewReadOnlyURIPrefix) {
			continue
		}
		rel := a.eng.VirtualRelPath(abs)
		if !strings.HasPrefix(rel, "..") {
			sess.RecentFiles = append(sess.RecentFiles, rel)
		}
	}
	_ = config.SaveSession(a.eng.RootDir(), sess)
	_ = a.eng.FlushCheckpointState()
}

// onEngineChanged runs on the UI thread after any engine state change (edits,
// diagnostics, breakpoints, debugger events, MCP activity).
func (a *App) onEngineChanged() {
	if a.eng != nil {
		a.invalidateDriftedLiveTargetsInDir(a.eng.RootDir())
	}
	a.requestFilesRefresh()
	if dbg, _ := a.eng.DebugState(context.Background()); dbg != nil && dbg.State == "paused" {
		// Reveal the Debug panel only when execution stops at a new location; while it stays
		// paused, other changes (diagnostics, debuggee output, breakpoint toggles) must not
		// pull the user away from the Terminal or any other tab they switched to.
		if dbg.CurrentPath != "" && dbg.CurrentLine > 0 &&
			(dbg.CurrentPath != a.lastDebugPausedPath || dbg.CurrentLine != a.lastDebugPausedLine) {
			a.lastDebugPausedPath = dbg.CurrentPath
			a.lastDebugPausedLine = dbg.CurrentLine
			a.showBottom = true
			a.bottomTab = bottomDebug
			a.navigateTo(dbg.CurrentPath, dbg.CurrentLine, 1)
		}
	} else if dbg == nil || dbg.State != "paused" {
		a.lastDebugPausedPath = ""
		a.lastDebugPausedLine = 0
	}
	a.syncBackgroundGoplsHibernateForDebug(a.hasActiveDebugSession())
}

func (a *App) bindEngineHooks(eng *engine.Engine) {
	eng.SetHooks(
		func() {
			a.postUI(func() {
				if a.eng != eng {
					return
				}
				a.onEngineChanged()
			})
		},
		func(absPath string, line, col int) {
			a.postUI(func() {
				if a.eng != eng {
					return
				}
				if a.cfg.FollowAgent {
					a.navigateTo(absPath, line, col)
				}
			})
		},
	)
	eng.SetWorkspaceChangeHook(func(ch engine.WorkspaceChange) {
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			a.editorConfigGen++
			if ch.TreeChanged || ch.GitChanged || len(ch.ReloadedFiles) > 0 {
				a.invalidateLiveTargetsInDir(eng.RootDir())
			}
			if ch.TreeChanged || ch.GitChanged {
				a.checkFileEditors()
				if a.plugins.mgr != nil {
					a.plugins.mgr.NotifyFilesChanged()
				}
			}
			if ch.TreeChanged {
				a.requestFilesRefresh()
			}
			if ch.GitChanged {
				a.scheduleGitRefreshFromWatcher()
				if a.page == 1 && a.gitDiffRelPath != "" && a.gitStatus.IsRepo {
					a.loadGitDiff(a.gitDiffRelPath, a.gitDiffStaged)
				}
			}
			if len(ch.ReloadedFiles) > 0 {
				a.statusMsg = fmt.Sprintf("已自动热重载磁盘变更: %s", ch.ReloadedFiles[0])
			}
		})
	})
}

// RunOptions configures optional initial target file/line and workspace lifecycle hooks.
type RunOptions struct {
	PluginDevelopment        *plugins.DevelopmentLaunch
	OnOpenDocument           func(path string)
	InitialFile              string
	InitialLine              int
	InitialCol               int
	DiffLeft                 string
	DiffRight                string
	RestoreWorkspaces        []string
	RestoredBackground       bool
	SkipWindowSessionPersist bool
	MCPGateway               *mcpserver.Gateway
	OnWorkspaceSwitch        func(*engine.Engine)
	OnOpenNewWindow          func(dir string)
	OnWindowClosed           func()
	OnInstallCLI             func() (string, error)
}

// Run launches the MyGo desktop application and blocks until exit.
// Optional onSwitch is invoked whenever the user switches to another workspace folder.
func Run(eng *engine.Engine, mcpLabel string, onSwitch ...func(*engine.Engine)) error {
	var opts RunOptions
	if len(onSwitch) > 0 {
		opts.OnWorkspaceSwitch = onSwitch[0]
	}
	return RunWithOptions(eng, mcpLabel, opts)
}

// RunWithOptions launches the MyGo desktop application with full startup options.
func RunWithOptions(eng *engine.Engine, mcpLabel string, opts RunOptions) error {
	windowSessionDisabled.Store(opts.SkipWindowSessionPersist)
	mygo.App.OnBeforeQuit(func(event *mygo.QuitEvent) {
		if !event.SessionEnding {
			for _, app := range snapshotWindowApps() {
				if app.preventFileEditorExit() {
					event.PreventDefault()
					clearAppQuitting()
					return
				}
			}
		}
		MarkAppQuitting()
	})
	mygo.App.OnWillQuit(func(_ *mygo.QuitEvent) {
		MarkAppQuitting()
	})
	mygo.App.OnQuitCanceled(func() {
		clearAppQuitting()
		cancelPendingRelaunchUI()
	})
	mygo.App.WhenReady(func() {
		installAppMenuBar()
		hasExtras := len(opts.RestoreWorkspaces) > 0 && opts.OnOpenNewWindow != nil
		if hasExtras {
			restoringWindows.Store(true)
		}
		primaryWin := openWorkspaceWindow(eng, mcpLabel, opts)
		if hasExtras {
			primaryClean := canonicalWorkspaceKey(eng.RootDir())
			seen := map[string]bool{primaryClean: true}
			restoringBackgroundWindows.Store(true)
			for _, dir := range opts.RestoreWorkspaces {
				clean := canonicalWorkspaceKey(dir)
				if clean == "" || seen[clean] {
					continue
				}
				seen[clean] = true
				opts.OnOpenNewWindow(filepath.Clean(dir))
			}
			restoringBackgroundWindows.Store(false)
			restoringWindows.Store(false)
			if primaryWin != nil {
				markWindowFocused(primaryWin)
				focusWindowFunc(primaryWin)
			}
			persistOpenWindowsSnapshot()
		}
	})
	if runtime.GOOS == "darwin" && opts.OnOpenDocument != nil {
		// Register before Run for cold launches. The window restoration callback
		// was registered first, so the document is opened and focused afterwards.
		off := mygo.App.OnOpenFile(func(path string) {
			mygo.App.WhenReady(func() { opts.OnOpenDocument(path) })
		})
		defer off()
	}
	return mygo.App.Run()
}

func pickInitialFile(files []engine.FileEntry) string {
	preferredExts := []string{".go", ".java", ".ts", ".tsx", ".py", ".rs", ".kt", ".js", ".jsx", ".md"}
	for _, ext := range preferredExts {
		for _, f := range files {
			if strings.EqualFold(filepath.Ext(f.RelPath), ext) {
				return f.AbsPath
			}
		}
	}
	if len(files) > 0 {
		return files[0].AbsPath
	}
	return ""
}

// File refreshes also deliver diagnostics and dirty flags. Only path changes
// affect Markdown links, including replacements in the middle of the list.
func (a *App) setWorkspaceFiles(files []engine.FileEntry) {
	if !slices.EqualFunc(a.files, files, func(x, y engine.FileEntry) bool {
		return x.RelPath == y.RelPath && x.AbsPath == y.AbsPath
	}) {
		a.filePathsVersion++
	}
	a.files = files
}

func (a *App) refreshFiles() {
	files, err := a.eng.ListFiles(context.Background(), "")
	if err == nil {
		a.setWorkspaceFiles(files)
	}
	a.workspaceDirs = a.eng.ListWorkspaceDirs()
	invalidateTreeModTimeCache()
}

// filesRefreshDebounce coalesces bursts of engine changes (debuggee output, diagnostics)
// into one background workspace walk.
const filesRefreshDebounce = 120 * time.Millisecond

// requestFilesRefresh re-walks the workspace for the explorer off the UI thread. A walk of
// a large repo takes 100ms+, so running it synchronously on every engine change froze the
// UI on each breakpoint toggle or debugger event. Without a window (tests) it is synchronous.
func (a *App) requestFilesRefresh() {
	if a.eng == nil || a.winClosed.Load() {
		return
	}
	if a.isHeadless() {
		a.refreshFiles()
		return
	}
	a.filesRefreshMu.Lock()
	if a.filesRefreshRunning {
		a.filesRefreshPending = true
		a.filesRefreshMu.Unlock()
		return
	}
	a.filesRefreshRunning = true
	a.filesRefreshMu.Unlock()
	go a.runFilesRefresh(a.eng)
}

func (a *App) runFilesRefresh(eng *engine.Engine) {
	for {
		time.Sleep(filesRefreshDebounce)
		if a.winClosed.Load() {
			a.filesRefreshMu.Lock()
			a.filesRefreshRunning = false
			a.filesRefreshPending = false
			a.filesRefreshMu.Unlock()
			return
		}
		files, err := eng.ListFiles(context.Background(), "")
		dirs := eng.ListWorkspaceDirs()
		a.postUI(func() {
			if a.eng != eng {
				return // workspace switched while walking
			}
			if err == nil {
				a.setWorkspaceFiles(files)
			}
			a.workspaceDirs = dirs
			invalidateTreeModTimeCache()
		})
		a.filesRefreshMu.Lock()
		if !a.filesRefreshPending {
			a.filesRefreshRunning = false
			a.filesRefreshMu.Unlock()
			return
		}
		a.filesRefreshPending = false
		a.filesRefreshMu.Unlock()
	}
}

func (a *App) activeProjectRoot() string {
	if a.eng == nil {
		return ""
	}
	if file := a.editingFile(); file != "" {
		return a.eng.RootDirForPath(file)
	}
	if a.emptyProjectRoot != "" {
		return a.emptyProjectRoot
	}
	return a.eng.RootDir()
}

func (a *App) resolveTreeAbsPath(rel string) string {
	if a.eng == nil {
		return filepath.Clean(rel)
	}
	if abs, _, err := a.eng.ResolvePath(rel); err == nil && abs != "" {
		return abs
	}
	return filepath.Clean(filepath.Join(a.eng.RootDir(), filepath.FromSlash(rel)))
}

func sameWorkspaceDir(a, b string) bool {
	return sameRawWorkspaceDir(a, b)
}

func (a *App) activeGitRootDir() string {
	if a.gitRepo != nil && a.gitRepo.Root() != "" {
		if a.activeGitRoot != "" && sameWorkspaceDir(a.activeGitRoot, a.gitRepo.Root()) {
			return a.activeGitRoot
		}
		return a.gitRepo.Root()
	}
	if a.activeGitRoot != "" {
		return a.activeGitRoot
	}
	if a.eng != nil {
		return a.eng.RootDir()
	}
	return ""
}

// gitRepoPathFor resolves a workspace virtual relative path or absolute path into
// its owning root directory and repo-local slash relative path for Git operations.
func (a *App) gitRepoPathFor(relOrAbs string) (string, string) {
	if a.eng == nil {
		return a.activeGitRootDir(), filepath.ToSlash(relOrAbs)
	}
	abs := relOrAbs
	if !filepath.IsAbs(abs) {
		abs = a.resolveTreeAbsPath(relOrAbs)
	}
	if r, localRel, ok := a.eng.RootForAbsPath(abs); ok {
		return r.Dir, localRel
	}
	return a.activeGitRootDir(), filepath.ToSlash(relOrAbs)
}

// resetGitStateForRepoSwitch immediately clears all cached Git status, branches,
// commits, and modal/log caches when switching projects or active Git roots so stale
// state from the previous repository never lingers while the new repo loads.
func (a *App) resetGitStateForRepoSwitch(rootDir string, preserveCachedStatus bool) {
	rootDir = filepath.Clean(strings.TrimSpace(rootDir))
	a.closeAllGitAdvancedModals()
	a.branchPickerOpen = false
	a.branchPickerSelected = ""
	a.branchPickerSelRemote = false
	a.newBranchOpen = false
	a.branchRenameOpen = false
	a.conflictsModalOpen = false
	a.ideaMergeOpen = false

	a.gitRefreshSeq++
	uiSt := a.gitLogState()
	uiSt.statusRefreshSeq++
	uiSt.branchesRefreshSeq++
	uiSt.logRefreshSeq++
	uiSt.resetForRepoSwitch()
	a.resetGitPushState()

	a.gitStatus = git.StatusSnapshot{}
	if preserveCachedStatus && rootDir != "" {
		if st, ok := a.gitStatusByRoot[rootDir]; ok {
			a.gitStatus = st
		}
	} else {
		a.gitStatusByRoot = make(map[string]git.StatusSnapshot)
	}
	a.gitLocalBranches = nil
	a.gitRemoteBranches = nil
	a.gitTags = nil
	a.gitWorktrees = nil
	a.gitCommits = nil
	a.gitNumStatStaged = make(map[string]git.LineStat)
	a.gitNumStatUnstaged = make(map[string]git.LineStat)
	a.gitLogAuthors = nil
	a.gitBranchFilter = "ALL"
	a.gitLogPathFilter = ""
	a.gitLogHighlight = ""
	a.gitLogIncludeUpstream = false
	a.gitBranchTreeQuery = ""
	a.gitFilterRelTarget = ""
	a.gitFilterRelAhead = 0
	a.gitFilterRelBehind = 0
	a.gitFilterRelValid = false
	a.gitCompareTarget = ""
	a.gitCompareSide = ""
	a.gitCompareResult = nil
	a.gitSelectedSHA = ""
	a.gitSelectedFiles = nil
	a.gitSelectedBranches = nil
	a.gitDiffRelPath = ""
	a.gitDiffStaged = false
	a.gitDiffResult = nil
	a.gitBlameByFile = make(map[string][]git.BlameLine)
	a.gitBlameLoading = make(map[string]bool)
}

func (a *App) setActiveGitRoot(rootDir string) {
	rootDir = filepath.Clean(strings.TrimSpace(rootDir))
	if rootDir == "" {
		return
	}
	if git.SamePath(a.activeGitRoot, rootDir) && a.gitRepo != nil {
		return
	}
	a.switchGitRootState(rootDir)
	a.activeGitRoot = rootDir
	a.gitRepo = git.NewRepo(rootDir)
	if a.deferWorkspaceInit {
		return
	}
	a.resetGitStateForRepoSwitch(rootDir, true)
	for _, dt := range a.diffTabs {
		if dt.Loading && dt.Kind != diffTabCompare {
			a.loadGitDiffIntoTab(dt)
		}
	}
	a.refreshGit()
	a.onGitStateRefreshedForPR()
	a.scheduleGitAutoFetch()
}

func (a *App) syncPrimaryTab() {
	a.editingSplit = false
	a.emptyProjectRoot = ""
	if a.navCancel != nil && a.navPendingKey.doc != nil && a.navPendingKey.doc.AbsPath != a.activeAbs {
		a.cancelPendingNav()
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc != nil && a.peekDefKey.doc.AbsPath != a.activeAbs {
		a.cancelPendingPeek()
	}
	a.syncEditingTarget()
}

func (a *App) syncEditingTarget() {
	if a.eng == nil {
		return
	}
	path := a.editingFile()
	line, col := 0, 0
	if tab := a.tabs[path]; tab != nil {
		st := tab.editor
		if a.editingSplit && a.splitOpen && a.splitEditor != nil {
			st = a.splitEditor
		}
		if st != nil {
			pos := st.CursorPos()
			line, col = pos.Line+1, pos.Col+1
		}
	}
	a.eng.SetActiveCursor(path, line, col)
	if a.ai.mgr != nil {
		a.ai.mgr.SetSelectedFolder(a.emptyProjectRoot)
	}
	if a.eng.IsMultiRoot() && a.pinnedGitRoot == "" {
		if dir := a.activeProjectRoot(); dir != "" && dir != a.activeGitRoot {
			a.setActiveGitRoot(dir)
		}
	}
}

func (a *App) activeRelPath() string {
	if tab := a.currentTab(); tab != nil {
		return tab.doc.RelPath
	}
	return ""
}

func (a *App) openFileTab(path string) {
	if strings.HasPrefix(path, reviewReadOnlyURIPrefix) {
		a.openWorktreeReadOnlyFile(path)
		return
	}
	tab, err := a.ensureTab(path)
	if err != nil {
		a.statusMsg = err.Error()
		return
	}
	prevAbs := a.activeAbs
	if prevAbs != "" && prevAbs != tab.doc.AbsPath {
		if !a.navigatingHistory {
			a.pushHistory()
		}
		a.maybeAutoSaveOnFocusLeave(prevAbs)
	}
	a.activeDiffKey = ""
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.agents.activeReviewKey = ""
	a.page = 0
	a.activeAbs = tab.doc.AbsPath
	a.suppressAutoFocusAbs = ""
	if a.navCancel != nil && a.navPendingKey.doc != nil && a.navPendingKey.doc != tab.doc {
		a.cancelPendingNav()
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc != nil && a.peekDefKey.doc != tab.doc {
		a.cancelPendingPeek()
	}
	if a.provisionalAbs == tab.doc.AbsPath {
		a.provisionalAbs = ""
	}
	if !slices.Contains(a.openOrder, tab.doc.AbsPath) {
		a.openOrder = append(a.openOrder, tab.doc.AbsPath)
	}
	a.recordTabVisit(tab.doc.AbsPath)
	a.maybeOpenFileEditor(tab)
	if a.cfg.AutoFollowTree {
		a.revealFileInTree(tab.doc.RelPath)
	} else {
		a.expandAncestors(tab.doc.RelPath)
	}
}

// openFilePreview opens path in Winc's single reusable Provisional (preview) tab
// slot when single-clicked in the file tree, preventing tab explosion while browsing.
func (a *App) openFilePreview(path string) {
	tab, err := a.ensureTab(path)
	if err != nil {
		a.statusMsg = err.Error()
		return
	}
	abs := tab.doc.AbsPath
	prevAbs := a.activeAbs
	if prevAbs != "" && prevAbs != abs {
		if !a.navigatingHistory {
			a.pushHistory()
		}
		a.maybeAutoSaveOnFocusLeave(prevAbs)
	}
	a.activeDiffKey = ""
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.agents.activeReviewKey = ""
	a.page = 0
	if a.navCancel != nil && a.navPendingKey.doc != nil && a.navPendingKey.doc != tab.doc {
		a.cancelPendingNav()
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc != nil && a.peekDefKey.doc != tab.doc {
		a.cancelPendingPeek()
	}
	// If already open, activate it (and pin if clicking the current preview tab again).
	if slices.Contains(a.openOrder, abs) {
		if a.provisionalAbs == abs && a.activeAbs == abs {
			a.provisionalAbs = ""
			a.maybeOpenFileEditor(tab)
		}
		a.activeAbs = abs
		a.recordTabVisit(abs)
		return
	}
	// Replace existing unmodified provisional tab in-place if present, closing the
	// replaced document in Engine/LSP so single-clicking files never leaks gopls buffers.
	if a.provisionalAbs != "" {
		oldProv := a.provisionalAbs
		if prev, ok := a.tabs[oldProv]; ok && prev.surface == nil && !prev.modified() {
			if idx := slices.Index(a.openOrder, oldProv); idx >= 0 {
				a.openOrder[idx] = abs
				if oldProv != abs && oldProv != a.splitAbs && !slices.Contains(a.splitOpenOrder, oldProv) {
					delete(a.tabs, oldProv)
					a.releaseMarkdownPreview(oldProv)
					if mIdx := slices.Index(a.tabMRU, oldProv); mIdx >= 0 {
						a.tabMRU = slices.Delete(a.tabMRU, mIdx, mIdx+1)
					}
					if a.eng != nil {
						if prev.doc != nil && prev.doc.OpenGeneration() != 0 {
							a.eng.CloseDocumentIfGeneration(oldProv, prev.doc.OpenGeneration())
						} else {
							a.eng.CloseDocument(oldProv)
						}
					}
				}
				a.provisionalAbs = abs
				a.activeAbs = abs
				a.recordTabVisit(abs)
				return
			}
		}
	}
	a.openOrder = append(a.openOrder, abs)
	a.provisionalAbs = abs
	a.activeAbs = abs
	a.recordTabVisit(abs)
}

// openInSplit opens path in the right Split Editor pane with an independent
// editor.State sharing the same live Buffer.
func (a *App) openInSplit(path string) {
	tab, err := a.ensureTabWithMode(path, a.isDeferringLSPUntilFocus())
	if err != nil {
		a.statusMsg = err.Error()
		return
	}
	if a.splitAbs != tab.doc.AbsPath || a.splitEditor == nil {
		st := &editor.State{
			Buffer:     tab.doc.Buffer,
			DiffBase:   tab.editor.DiffBase,
			WrapGuides: []int{100},
		}
		a.bindEditorCallbacksForState(tab, st)
		a.splitEditor = st
		a.splitAbs = tab.doc.AbsPath
	}
	if !slices.Contains(a.splitOpenOrder, tab.doc.AbsPath) {
		a.splitOpenOrder = append(a.splitOpenOrder, tab.doc.AbsPath)
	}
	a.splitOpen = true
	if a.provisionalAbs == tab.doc.AbsPath {
		a.provisionalAbs = ""
	}
	a.maybeOpenFileEditor(tab)
	a.ensureSplitFileEditor(tab)
	a.activeDiffKey = ""
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 0
	a.syncLSPHotTabs()
}

func (a *App) toggleSplitPane() {
	if a.splitOpen {
		a.splitOpen = false
		a.setEditingSplit(false)
		a.syncLSPHotTabs()
		return
	}
	// Pick a smart default right-pane file: sibling _test.go / impl file if present, else active file.
	if a.activeAbs != "" {
		target := a.activeAbs
		if strings.HasSuffix(target, "_test.go") {
			if impl := strings.TrimSuffix(target, "_test.go") + ".go"; slices.Contains(a.openOrder, impl) {
				target = impl
			}
		} else if strings.HasSuffix(target, ".go") {
			testCand := strings.TrimSuffix(target, ".go") + "_test.go"
			for _, f := range a.files {
				if f.AbsPath == testCand {
					target = testCand
					break
				}
			}
		}
		a.openInSplit(target)
	}
}

func (a *App) closeTab(absPath string) {
	wasActive := a.editingFile()
	defer func() {
		if wasActive != a.editingFile() {
			a.syncEditingTarget()
		}
	}()
	if t := a.tabs[absPath]; t != nil && t.surface != nil {
		if t.modified() || t.surface.busy && t.surface.session != nil {
			a.requestCloseTab(absPath)
			return
		}
		a.releaseFileEditor(t, "clean")
	}
	if a.provisionalAbs == absPath {
		a.provisionalAbs = ""
	}
	if idx := slices.Index(a.splitOpenOrder, absPath); idx >= 0 {
		a.splitOpenOrder = slices.Delete(a.splitOpenOrder, idx, idx+1)
	}
	if a.splitAbs == absPath {
		if len(a.splitOpenOrder) > 0 {
			next := a.splitOpenOrder[len(a.splitOpenOrder)-1]
			a.splitAbs = ""
			a.splitEditor = nil
			a.openInSplit(next)
		} else {
			a.splitOpen = false
			a.splitAbs = ""
			a.splitEditor = nil
		}
	}
	if !a.splitOpen {
		a.editingSplit = false
	}
	idx := slices.Index(a.openOrder, absPath)
	if idx < 0 {
		return
	}
	a.openOrder = slices.Delete(a.openOrder, idx, idx+1)
	if !strings.HasPrefix(absPath, reviewReadOnlyURIPrefix) {
		a.recordClosedTab(absPath)
	}
	if mIdx := slices.Index(a.tabMRU, absPath); mIdx >= 0 {
		a.tabMRU = slices.Delete(a.tabMRU, mIdx, mIdx+1)
	}
	closedTab := a.tabs[absPath]
	if a.navCancel != nil && a.navPendingKey.doc != nil &&
		((closedTab != nil && a.navPendingKey.doc == closedTab.doc) || a.navPendingKey.doc.AbsPath == absPath) {
		a.cancelPendingNav()
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc != nil &&
		((closedTab != nil && a.peekDefKey.doc == closedTab.doc) || a.peekDefKey.doc.AbsPath == absPath) {
		a.cancelPendingPeek()
	}
	delete(a.tabs, absPath)
	a.releaseMarkdownPreview(absPath)
	if a.eng != nil && !strings.HasPrefix(absPath, reviewReadOnlyURIPrefix) {
		if closedTab != nil && closedTab.doc != nil && closedTab.doc.OpenGeneration() != 0 {
			a.eng.CloseDocumentIfGeneration(absPath, closedTab.doc.OpenGeneration())
		} else {
			a.eng.CloseDocument(absPath)
		}
	}
	if a.activeAbs == absPath {
		if len(a.openOrder) == 0 {
			a.activeAbs = ""
		} else if idx >= len(a.openOrder) {
			a.activeAbs = a.openOrder[len(a.openOrder)-1]
		} else {
			a.activeAbs = a.openOrder[idx]
		}
	}
	a.syncLSPHotTabs()
}

func (a *App) ensureTab(path string) (*editorTab, error) {
	return a.ensureTabWithMode(path, false)
}

func (a *App) ensureTabDeferredLSP(path string) (*editorTab, error) {
	return a.ensureTabWithMode(path, true)
}

func (a *App) openFileTabDeferredLSP(path string) {
	tab, err := a.ensureTabDeferredLSP(path)
	if err != nil {
		return
	}
	if !slices.Contains(a.openOrder, tab.doc.AbsPath) {
		a.openOrder = append(a.openOrder, tab.doc.AbsPath)
	}
	a.activeDiffKey = ""
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.agents.activeReviewKey = ""
	a.activeAbs = tab.doc.AbsPath
	if a.navCancel != nil && a.navPendingKey.doc != nil && a.navPendingKey.doc != tab.doc {
		a.cancelPendingNav()
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc != nil && a.peekDefKey.doc != tab.doc {
		a.cancelPendingPeek()
	}
	a.recordTabVisit(tab.doc.AbsPath)
	a.maybeOpenFileEditor(tab)
}

func (a *App) ensureTabWithMode(path string, deferLSP bool) (*editorTab, error) {
	if !deferLSP && a.plugins.mgr != nil && (len(a.cfg.Plugins.EditorDefaults) > 0 || len(a.plugins.editorDefaults) > 0) {
		choice, _ := a.resolveEditor(path, "")
		deferLSP = choice.Value.Source == "bytes"
	}
	var (
		doc *engine.Document
		err error
	)
	if deferLSP {
		doc, err = a.eng.GetOrOpenDocumentDeferredLSP(path)
	} else {
		doc, err = a.eng.GetOrOpenDocument(path)
	}
	if err != nil {
		return nil, err
	}
	if tab, ok := a.tabs[doc.AbsPath]; ok {
		return tab, nil
	}

	st := &editor.State{
		Buffer:     doc.Buffer,
		DiffBase:   doc.Original,
		WrapGuides: []int{100},
	}
	diff := &editor.DiffState{
		Old:           doc.Original,
		New:           doc.Buffer,
		Editable:      true,
		HunkActions:   true,
		LineSelection: true,
	}
	tab := &editorTab{
		doc:         doc,
		editor:      st,
		diff:        diff,
		lastVersion: doc.Buffer.Version(),
	}
	a.bindEditorCallbacks(tab)
	a.tabs[doc.AbsPath] = tab
	// Desktop tabs load HEAD when first displayed, after Git status arrives.
	// Keep synchronous initialization for headless callers.
	if a.win == nil && !a.deferWorkspaceInit {
		a.loadHeadDiffBase(tab)
	}
	return tab, nil
}

// loadHeadDiffBase requests HEAD once a visible tab's repository is known.
// Until then its gutter compares against the on-disk buffer.
func (a *App) loadHeadDiffBase(tab *editorTab) {
	if tab == nil || tab.headLoaded || a.deferWorkspaceInit {
		return
	}
	if len(a.gitStatusByRoot) == 0 && !a.gitStatus.IsRepo {
		return
	}
	abs := tab.doc.AbsPath
	root, rel := a.gitRepoPathFor(abs)
	if !filepath.IsLocal(rel) {
		return
	}
	repo := a.gitRepo
	status, known := a.gitStatusByRoot[filepath.Clean(root)]
	if filepath.Clean(root) == filepath.Clean(a.activeGitRoot) {
		status = a.gitStatus
	} else {
		// Resolve secondary repositories off the UI thread too.
		repo = nil
	}
	if !status.IsRepo {
		// Retry on the next frame only if status is still pending.
		tab.headLoaded = known
		return
	}
	tab.headLoaded = true

	load := func() *editor.Buffer {
		if repo == nil {
			repo = git.NewRepo(root)
		}
		// A workspace folder may be nested below the Git top-level.
		if filepath.Clean(repo.Root()) != filepath.Clean(root) {
			prefix, err := filepath.Rel(git.CanonicalPath(repo.Root()), git.CanonicalPath(root))
			if err != nil || !filepath.IsLocal(prefix) {
				return nil
			}
			rel = filepath.Join(prefix, rel)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		text, err := repo.ShowHEADFile(ctx, rel)
		if err != nil {
			return nil
		}
		return editor.NewBuffer(text)
	}
	if a.win == nil {
		if base := load(); base != nil {
			tab.editor.DiffBase = base
		}
		return
	}
	go func() {
		if base := load(); base != nil {
			a.postUI(func() {
				if a.tabs[abs] == tab {
					tab.editor.DiffBase = base
				}
			})
		}
	}()
}

func (a *App) bindEditorCallbacks(tab *editorTab) {
	a.bindEditorCallbacksForState(tab, tab.editor)
}

func (a *App) bindEditorCallbacksForState(tab *editorTab, st *editor.State) {
	doc := tab.doc

	st.OnInput = func(ev ui.InputEvent) bool {
		isUndo := (ev.Kind == ui.InputCommand && ev.Text == "undo") ||
			(ev.Kind == ui.InputKeyDown && ev.Mods == ui.Cmd && ev.Key == ui.KeyZ)
		isRedo := (ev.Kind == ui.InputCommand && ev.Text == "redo") ||
			(ev.Kind == ui.InputKeyDown && ev.Mods == ui.Cmd|ui.Shift && ev.Key == ui.KeyZ) ||
			(ui.Cmd == ui.Ctrl && ev.Kind == ui.InputKeyDown && ev.Mods == ui.Ctrl && ev.Key == ui.KeyY)
		if isUndo {
			if doc.Buffer != nil && doc.Buffer.CanUndo() {
				a.lastTextUndoAt = time.Now()
				return false
			}
			if !ev.Repeat && a.canFallbackEditorFSUndo(doc) {
				return a.undoWorkspaceFS()
			}
		} else if isRedo {
			if doc.Buffer != nil && doc.Buffer.CanRedo() {
				a.lastTextUndoAt = time.Now()
				return false
			}
			if !ev.Repeat && a.canFallbackEditorFSRedo(doc) {
				return a.redoWorkspaceFS()
			}
		}
		return false
	}

	st.OnCompletion = func(r editor.CompletionRequest) {
		eng := a.eng
		if eng == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			items, err := eng.Complete(ctx, doc, r.Offset)
			if err != nil || len(items) == 0 {
				return
			}
			a.postUI(func() {
				if a.eng == eng && doc.Buffer.Version() == r.Version {
					st.ShowCompletions(r.Offset-len(r.Prefix), items)
				}
			})
		}()
	}

	st.RenderHover = func(c *ui.Context, panel ui.Element, h *editor.HoverCard) {
		a.renderEditorHover(c, panel, st, h, doc.AbsPath)
	}
	st.OnHover = func(r editor.HoverRequest) {
		eng := a.eng
		if eng == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			txt, start, end, err := eng.HoverAtOffset(ctx, doc, r.Offset)
			if err != nil || txt == "" {
				return
			}
			a.postUI(func() {
				if a.eng == eng && doc.Buffer.Version() == r.Version {
					st.ShowHover(start, end, txt, nil)
				}
			})
		}()
	}

	st.OnDefinition = func(offset int) {
		if a.cfg.SmartJumpImpl {
			a.smartJump(doc, offset)
		} else {
			a.jumpRawDefinition(doc, offset)
		}
	}

	st.RenderCompletions = func(c *ui.Context, panel ui.Element, m *editor.CompletionMenu) {
		items := m.Items()
		if sel := m.Selected(); sel >= 0 && sel < len(items) {
			tab.compOpen = true
			tab.compSeenThisTick = true
			tab.compSelLabel = items[sel].Label
			tab.compSelDetail = items[sel].Detail
			tab.compVer = doc.Buffer.Version()
		}
		editor.DefaultCompletions(c, panel, m)
	}

	st.ContextMenu = func(m *ui.Menu) {
		m.Separator()
		if m.Item("✨ AI 内联编辑").Trailing(a.shortcutHint(keymap.ActionInlineAIEdit)).Chosen() {
			a.openInlineAIEdit(nil)
		}
		if m.Item("✨ 发送选区到 AI 侧栏").Trailing(a.shortcutHint(keymap.ActionSendSelectionToAI)).Chosen() {
			a.sendSelectionToAI(nil)
		}
		if m.Item("快速修复 / 自动导包").Trailing(a.shortcutHint(keymap.ActionShowIntentionActions)).Chosen() {
			sel := st.Selection()
			a.openQuickFixRange(doc, sel.Anchor, sel.Head)
		}
		if m.Item("跨文件重命名符号").Trailing(a.shortcutHint(keymap.ActionRenameElement)).Chosen() {
			a.openRenameSymbol(doc, st.Cursor())
		}
		if doc.LanguageID == "go" && m.Item("代码生成 (Generate...)").Trailing(a.shortcutHint(keymap.ActionGenerate)).Chosen() {
			a.openGenerateModal(tab)
		}
		m.Separator()
		if m.Item("智能跳转到实现 / 定义").Trailing(a.shortcutHint(keymap.ActionGotoDeclaration)).Chosen() {
			a.smartJump(doc, st.Cursor())
		}
		if m.Item("快速定义预览 (Quick Definition)").Trailing(a.shortcutHint(keymap.ActionQuickDefinition)).Chosen() {
			a.openQuickDefinitionPeek(doc, st.Cursor())
		}
		if m.Item("跳转到类型定义").Trailing(a.shortcutHint(keymap.ActionGotoTypeDeclaration)).Chosen() {
			a.jumpTypeDefinition(doc, st.Cursor())
		}
		if m.Item("查看接口 / 声明").Chosen() {
			a.jumpRawDefinition(doc, st.Cursor())
		}
		if m.Item("列出全部接口实现").Trailing(a.shortcutHint(keymap.ActionGotoImplementation)).Chosen() {
			a.jumpImplementations(doc, st.Cursor())
		}
		if m.Item("查找所有用法 (Find Usages)").Trailing(a.shortcutHint(keymap.ActionFindUsages)).Chosen() {
			a.findUsages(doc, st.Cursor())
		}
		if m.Item("调用层级 (Call Hierarchy)").Trailing(a.shortcutHint(keymap.ActionCallHierarchy)).Chosen() {
			a.openCallHierarchy(doc, st.Cursor())
		}
		if m.Item("类型层级 (Type Hierarchy)").Trailing(a.shortcutHint(keymap.ActionTypeHierarchy)).Chosen() {
			a.openTypeHierarchy(doc, st.Cursor())
		}
		m.Separator()
		if m.Item("整理导入并格式化").Trailing(a.shortcutHint(keymap.ActionReformatCode)).Chosen() {
			go a.formatTab(tab)
		}
		if m.Item("文件内查找与替换").Trailing(a.shortcutHint(keymap.ActionFind)).Chosen() {
			a.openFindBar(true)
		}
		pos := st.CursorPos()
		if m.Item("折叠当前代码块").Trailing(keymap.DisplayStroke("⌘-")).Chosen() {
			st.Fold(pos.Line)
		}
		if m.Item("展开当前代码块").Trailing(keymap.DisplayStroke("⌘=")).Chosen() {
			st.Unfold(pos.Line)
		}
		if m.Item("折叠全部 Import").Trailing(a.shortcutHint(keymap.ActionCollapseAll)).Chosen() {
			st.FoldImports()
		}
		nextOcc, _ := keymap.OccurrenceSelectionStrokes()
		if m.Item("选中下一个相同词 (多光标)").Trailing(keymap.DisplayStroke(nextOcc)).Chosen() {
			st.Run(editor.SelectNext)
		}
		m.Separator()
		if m.Item("切换当前行断点").Trailing(a.shortcutHint(keymap.ActionToggleBreakpoint)).Chosen() {
			_, _ = a.eng.ToggleBreakpoint(context.Background(), doc.AbsPath, pos.Line+1, "", "user")
		}
		if m.Item("添加 / 移除书签").Trailing(a.shortcutHint(keymap.ActionToggleBookmark)).Chosen() {
			a.toggleBookmark()
		}
		if doc.LanguageID == "go" {
			if isPackageMainFile(tab) {
				pkg := "."
				if dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(doc.RelPath))); dir != "." && dir != "" {
					pkg = "./" + dir
				}
				if m.Item("运行 main 程序 (go run)").Chosen() {
					a.runMainInTerminal(pkg)
				}
				if m.Item("使用 Delve 调试 main 程序").Chosen() {
					a.launchDebugPackage("debug", pkg)
				}
			} else {
				if m.Item("运行当前包测试").Chosen() {
					a.runTestsFiltered(a.currentPkgPattern(), "")
				}
				if m.Item("使用 Delve 调试当前包").Chosen() {
					a.launchDebugCurrentPkg("test")
				}
			}
		}
		m.Separator()
		if m.Item("审阅当前文件 Diff").Trailing(a.shortcutHint(keymap.ActionToggleDiff)).Chosen() {
			a.reviewWorkspaceFile(doc.AbsPath)
		}
		if m.Item("行内 Git Blame 提示").Checked(a.cfg.InlineBlame).Chosen() {
			a.cfg.InlineBlame = !a.cfg.InlineBlame
			a.persistSettings()
		}
		if m.Item("在文件树中定位此文件").Chosen() {
			a.focusSidebar(sidebarFiles)
			a.revealFileInTree(doc.RelPath)
		}
		if m.Item("复制 文件:行号 引用").Chosen() {
			ref := fmt.Sprintf("%s:%d", filepath.ToSlash(doc.RelPath), pos.Line+1)
			a.copyTextFallback(ref)
		}
	}

	st.OnGutterClick = func(line int) {
		added, err := a.eng.ToggleBreakpoint(context.Background(), doc.AbsPath, line+1, "", "user")
		if err != nil {
			a.statusMsg = err.Error()
			return
		}
		if added {
			a.statusMsg = fmt.Sprintf("设置断点 %s:%d", doc.RelPath, line+1)
		} else {
			a.statusMsg = fmt.Sprintf("移除断点 %s:%d", doc.RelPath, line+1)
		}
	}
}

type navRequestKey struct {
	kind       string           // "smart", "raw", "impl", "peek"
	doc        *engine.Document // exact document instance (distinguishes close+reopen!)
	docVer     uint64
	identStart int
	identEnd   int
}

func makeNavRequestKey(kind string, doc *engine.Document, offset int) (navRequestKey, string) {
	if doc == nil {
		return navRequestKey{kind: kind}, ""
	}
	var docVer uint64
	start, end, sym := 0, 0, ""
	if doc.Buffer != nil {
		docVer = doc.Buffer.Version()
		n := doc.Buffer.Len()
		clamped := offset
		if clamped < 0 {
			clamped = 0
		}
		if clamped > n {
			clamped = n
		}
		start, end, sym = engine.IdentifierRangeAtOffset(doc.Buffer, clamped)
		if sym == "" {
			start = clamped
			end = clamped
		}
	}
	return navRequestKey{
		kind:       kind,
		doc:        doc,
		docVer:     docVer,
		identStart: start,
		identEnd:   end,
	}, sym
}

func isGoTestEntrySymbol(sym string) bool {
	return strings.HasPrefix(sym, "Test") ||
		strings.HasPrefix(sym, "Benchmark") ||
		strings.HasPrefix(sym, "Fuzz") ||
		strings.HasPrefix(sym, "Example")
}

func (a *App) scheduleNavAfter(d time.Duration, fn func()) *time.Timer {
	if a.navAfterFunc != nil {
		return a.navAfterFunc(d, fn)
	}
	if a.isHeadless() {
		return nil
	}
	return time.AfterFunc(d, fn)
}

func (a *App) postNavUI(fn func()) {
	if fn == nil || a.winClosed.Load() {
		return
	}
	a.winMu.RLock()
	hasTarget := a.win != nil || a.testPostUIHook != nil
	a.winMu.RUnlock()
	if hasTarget {
		a.postUI(fn)
		return
	}
	if a.navAfterFunc != nil && a.isHeadless() {
		fn()
	}
}

func (a *App) clearPendingNavState() {
	if a.navPendingTimer != nil {
		a.navPendingTimer.Stop()
		a.navPendingTimer = nil
	}
	a.navPendingVisible = false
	a.navPendingKey = navRequestKey{}
	a.navPendingAnchor = popupAnchor{}
	a.navPendingPhase = ""
	a.navPendingActionZh = ""
	a.navPendingActionEn = ""
	a.navPendingLabel = ""
}

func (a *App) cancelPendingNav() {
	a.navSeq++
	if a.navCancel != nil {
		a.navCancel()
		a.navCancel = nil
	}
	a.clearPendingNavState()
}

func (a *App) cancelPendingPeek() {
	a.peekDefSeq++
	if a.peekDefCancel != nil {
		a.peekDefCancel()
		a.peekDefCancel = nil
	}
	a.peekDefLoading = false
	a.peekDefOpen = false
	a.peekDefKey = navRequestKey{}
}

func (a *App) cancelPendingNavIfDocVersionChanged(doc *engine.Document, ver uint64) {
	if doc == nil {
		return
	}
	if a.navCancel != nil && a.navPendingKey.doc == doc && a.navPendingKey.docVer != ver {
		a.cancelPendingNav()
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc == doc && a.peekDefKey.docVer != ver {
		a.cancelPendingPeek()
	}
}

func (a *App) invalidatePendingNavIfDocChanged() {
	onCodePage := a.page == 0 && a.activeDiffKey == "" && a.plugins.activeTabKey == "" && a.pr.activeTabKey == ""
	if a.navCancel != nil && a.navPendingKey.doc != nil {
		doc := a.navPendingKey.doc
		curTab := a.tabs[doc.AbsPath]
		isPrimary := onCodePage && a.activeAbs == doc.AbsPath
		isSplit := onCodePage && a.splitOpen && a.splitAbs == doc.AbsPath
		if curTab == nil || curTab.doc != doc ||
			(doc.Buffer != nil && doc.Buffer.Version() != a.navPendingKey.docVer) ||
			(!isPrimary && !isSplit) {
			a.cancelPendingNav()
		}
	}
	if a.peekDefCancel != nil && a.peekDefKey.doc != nil {
		doc := a.peekDefKey.doc
		curTab := a.tabs[doc.AbsPath]
		isPrimary := onCodePage && a.activeAbs == doc.AbsPath
		isSplit := onCodePage && a.splitOpen && a.splitAbs == doc.AbsPath
		if curTab == nil || curTab.doc != doc ||
			(doc.Buffer != nil && doc.Buffer.Version() != a.peekDefKey.docVer) ||
			(!isPrimary && !isSplit) {
			a.cancelPendingPeek()
		}
	}
}

func (a *App) formatPendingNavLabel(doc *engine.Document, phase engine.NavPhase, actionZh, actionEn string) string {
	switch phase {
	case engine.NavPhaseImplementations:
		return a.tr("正在查找接口实现...", "Finding implementations...")
	case engine.NavPhaseASTFallback:
		return a.tr("正在快速 AST 查找...", "Fast AST lookup...")
	}
	if actionZh == "" {
		actionZh = "查找定义"
	}
	if actionEn == "" {
		actionEn = "definition"
	}
	if doc != nil && a.eng != nil {
		lspName, lspStat := a.eng.LSPStatusForDoc(doc)
		progress := a.eng.LSPProgressForDoc(doc)
		if progress != "" {
			if lspName == "" {
				lspName = "LSP"
			}
			return a.tr(
				fmt.Sprintf("正在等待 %s 索引（%s）并%s...", lspName, progress, actionZh),
				fmt.Sprintf("Waiting for %s indexing (%s) to %s...", lspName, progress, actionEn),
			)
		}
		if strings.Contains(lspStat, "start") || lspStat == "idle" || lspStat == "hibernated" {
			if lspName == "" {
				lspName = "LSP"
			}
			return a.tr(
				fmt.Sprintf("正在启动 %s 并%s...", lspName, actionZh),
				fmt.Sprintf("Starting %s to %s...", lspName, actionEn),
			)
		}
	}
	return a.tr("正在"+actionZh+"...", "Looking up "+actionEn+"...")
}

func (a *App) livePendingNavLabel() string {
	if a.navPendingPhase == engine.NavPhaseImplementations || a.navPendingPhase == engine.NavPhaseASTFallback {
		if a.navPendingLabel != "" {
			return a.navPendingLabel
		}
		return a.formatPendingNavLabel(a.navPendingKey.doc, a.navPendingPhase, a.navPendingActionZh, a.navPendingActionEn)
	}
	if a.navPendingKey.doc != nil && a.eng != nil {
		if progress := a.eng.LSPProgressForDoc(a.navPendingKey.doc); progress != "" {
			lspName, _ := a.eng.LSPStatusForDoc(a.navPendingKey.doc)
			if lspName == "" {
				lspName = "LSP"
			}
			return a.tr(
				fmt.Sprintf("正在等待 %s 索引（%s）...", lspName, progress),
				fmt.Sprintf("Waiting for %s indexing (%s)...", lspName, progress),
			)
		}
	}
	if a.navPendingLabel != "" {
		return a.navPendingLabel
	}
	return a.formatPendingNavLabel(a.navPendingKey.doc, a.navPendingPhase, a.navPendingActionZh, a.navPendingActionEn)
}

func (a *App) formatASTFallbackStatus(reason string) string {
	switch reason {
	case "indexing":
		return a.tr("⚡ 快速 AST 跳转 · gopls 索引中", "⚡ Fast AST jump · gopls indexing")
	case "starting":
		return a.tr("⚡ 快速 AST 跳转 · gopls 启动中", "⚡ Fast AST jump · gopls starting")
	case "large_file", "unsaved_large_file":
		return a.tr("⚡ 本地快速跳转 · 大文件", "⚡ Fast local jump · large file")
	case "lsp_slow":
		return a.tr("⚡ 快速 AST 跳转 · gopls 响应较慢", "⚡ Fast AST jump · gopls busy")
	case "lsp_unavailable":
		return a.tr("⚡ 快速 AST 跳转 · gopls 未运行", "⚡ Fast AST jump · gopls unavailable")
	default:
		return a.tr("⚡ 快速 AST 跳转", "⚡ Fast AST jump")
	}
}

func (a *App) showTransientStatus(msg string) {
	msg = strings.TrimSpace(msg)
	if a.transientStatusTimer != nil {
		a.transientStatusTimer.Stop()
		a.transientStatusTimer = nil
	}
	a.transientStatusSeq++
	seq := a.transientStatusSeq
	a.transientStatusMsg = msg
	if msg == "" {
		return
	}
	delay := a.transientStatusDelay
	if delay <= 0 {
		delay = 3 * time.Second
	}
	a.transientStatusTimer = a.scheduleNavAfter(delay, func() {
		a.postNavUI(func() {
			if seq != a.transientStatusSeq {
				return
			}
			a.transientStatusMsg = ""
			a.transientStatusTimer = nil
		})
	})
}

func (a *App) beginNavRequest(doc *engine.Document, actionZh, actionEn string) (context.Context, context.CancelFunc, uint64) {
	a.cancelPendingNav()
	seq := a.navSeq
	ctx, cancel := context.WithTimeout(context.Background(), lspNavTimeout)
	a.navCancel = cancel
	a.navPendingPhase = engine.NavPhaseDefinition
	a.navPendingActionZh = actionZh
	a.navPendingActionEn = actionEn
	if doc != nil {
		a.navPendingLabel = a.formatPendingNavLabel(doc, engine.NavPhaseDefinition, actionZh, actionEn)
		a.statusMsg = a.navPendingLabel
	}
	return ctx, cancel, seq
}

func (a *App) beginNavRequestKeyed(key navRequestKey, anchor popupAnchor, actionZh, actionEn string) (ctx context.Context, cancel context.CancelFunc, seq uint64, reused bool) {
	if a.navCancel != nil && a.navPendingKey == key && key.doc != nil {
		a.navPendingAnchor = anchor
		a.navPendingVisible = true
		if a.navPendingTimer != nil {
			a.navPendingTimer.Stop()
			a.navPendingTimer = nil
		}
		a.navPendingLabel = a.formatPendingNavLabel(key.doc, a.navPendingPhase, a.navPendingActionZh, a.navPendingActionEn)
		a.statusMsg = a.navPendingLabel
		return nil, nil, a.navSeq, true
	}
	a.cancelPendingNav()
	seq = a.navSeq
	ctx, cancel = context.WithTimeout(context.Background(), lspNavTimeout)
	a.navCancel = cancel
	a.navPendingKey = key
	a.navPendingAnchor = anchor
	a.navPendingPhase = engine.NavPhaseDefinition
	a.navPendingActionZh = actionZh
	a.navPendingActionEn = actionEn
	a.navPendingLabel = a.formatPendingNavLabel(key.doc, engine.NavPhaseDefinition, actionZh, actionEn)
	a.statusMsg = a.navPendingLabel

	delay := a.navPendingDelay
	if delay <= 0 {
		delay = 150 * time.Millisecond
	}
	a.navPendingTimer = a.scheduleNavAfter(delay, func() {
		a.postNavUI(func() {
			if seq != a.navSeq || a.navCancel == nil {
				return
			}
			a.navPendingVisible = true
		})
	})
	return ctx, cancel, seq, false
}

func (a *App) formatNavError(doc *engine.Document, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		lspName := "LSP"
		progress := ""
		if doc != nil {
			if name, _ := a.eng.LSPStatusForDoc(doc); name != "" {
				lspName = name
			}
			progress = a.eng.LSPProgressForDoc(doc)
		}
		if progress != "" {
			return a.tr(
				fmt.Sprintf("%s 仍在索引大项目（%s），跳转超时，请稍后重试", lspName, progress),
				fmt.Sprintf("%s is still indexing (%s); navigation timed out, please retry", lspName, progress),
			)
		}
		return a.tr(
			fmt.Sprintf("%s 加载大项目耗时较长，跳转超时，请稍后重试", lspName),
			fmt.Sprintf("%s is taking longer to index the workspace; navigation timed out, please retry", lspName),
		)
	}
	return err.Error()
}

func (a *App) viewportSize(c *ui.Context) (float32, float32) {
	if c != nil {
		if w, h := c.Size(); w > 0 && h > 0 {
			return w, h
		}
		if b := a.rootHandle.Bounds(c); b.W > 0 && b.H > 0 {
			return b.W, b.H
		}
	}
	return 1280, 820
}

func (a *App) activeNavTarget(tab *editorTab) (*engine.Document, int) {
	if a.splitOpen && a.splitEditor != nil && a.splitEditor.Focused() {
		if stTab, ok := a.tabs[a.splitAbs]; ok && stTab != nil && stTab.doc != nil {
			return stTab.doc, a.splitEditor.Cursor()
		}
	}
	if tab != nil && tab.doc != nil && tab.editor != nil {
		return tab.doc, tab.editor.Cursor()
	}
	return nil, 0
}

func (a *App) caretAnchorOnly(doc *engine.Document, offset int) popupAnchor {
	if doc == nil {
		return popupAnchor{}
	}
	var (
		st     *editor.State
		edRect ui.Rect
	)
	if a.splitOpen && a.splitEditor != nil && a.splitAbs == doc.AbsPath && a.splitEditor.Focused() && a.lastSplitEditorRect.W > 0 {
		st = a.splitEditor
		edRect = a.lastSplitEditorRect
	} else if tab, ok := a.tabs[doc.AbsPath]; ok && tab != nil && tab.editor != nil && a.lastEditorRect.W > 0 {
		st = tab.editor
		edRect = a.lastEditorRect
	}
	if st == nil || edRect.W <= 0 || edRect.H <= 0 {
		return popupAnchor{}
	}
	r, ok := st.Rect(offset)
	if !ok {
		return popupAnchor{}
	}
	// Caret scrolled out of the editor's visible viewport -> do not anchor off-screen.
	if r.Y+r.H < 0 || r.Y > edRect.H {
		return popupAnchor{}
	}
	x := edRect.X + r.X
	if x < edRect.X {
		x = edRect.X
	}
	if x > edRect.X+edRect.W {
		x = edRect.X + edRect.W
	}
	topY := edRect.Y + r.Y
	bottomY := edRect.Y + r.Y + r.H
	if bottomY <= topY {
		bottomY = topY + 18
	}
	if topY < edRect.Y {
		topY = edRect.Y
	}
	if bottomY > edRect.Y+edRect.H {
		bottomY = edRect.Y + edRect.H
	}
	return popupAnchor{X: x, TopY: topY, BottomY: bottomY, Valid: true}
}

func (a *App) pointerAnchorOnly() popupAnchor {
	if !a.hasLastPointer {
		return popupAnchor{}
	}
	return popupAnchor{
		X:       a.lastPointerX,
		TopY:    a.lastPointerY - 8,
		BottomY: a.lastPointerY + 10,
		Valid:   true,
	}
}

// captureCaretAnchor anchors keyboard-triggered popups (⌘B, ⌥⌘B, ⌥F7) to the
// active editor caret line, falling back to pointer position if the caret is off-screen.
func (a *App) captureCaretAnchor(doc *engine.Document, offset int) popupAnchor {
	if anc := a.caretAnchorOnly(doc, offset); anc.Valid {
		return anc
	}
	return a.pointerAnchorOnly()
}

// capturePointerAnchor anchors mouse-triggered popups (⌘+Click, right-click menu)
// to the mouse pointer position, falling back to the editor caret if unavailable.
func (a *App) capturePointerAnchor(doc *engine.Document, offset int) popupAnchor {
	if anc := a.pointerAnchorOnly(); anc.Valid {
		return anc
	}
	return a.caretAnchorOnly(doc, offset)
}

func (a *App) openNavChoices(symbol string, isParent bool, choices []engine.NavChoice, anchor popupAnchor) {
	a.openNavChoicesWithMeta(symbol, isParent, choices, anchor, "", "")
}

func (a *App) openNavChoicesWithMeta(symbol string, isParent bool, choices []engine.NavChoice, anchor popupAnchor, source engine.NavSource, fallbackReason string) {
	a.usagesOpen = false
	a.navChoices = choices
	a.navChoicesDataSeq++
	a.navChoicesOpen = len(choices) > 0
	a.navChoicesSymbol = symbol
	a.navChoicesParent = isParent
	a.navChoicesSource = source
	a.navChoicesFallbackReason = fallbackReason
	a.navChoicesSelIdx = 0
	a.navChoicesFilter = "all"
	a.navChoicesQuery = ""
	a.navChoicesAnchor = anchor
	a.navChoicesScroll.Y = 0
	a.navChoicesScrollToSel = false
}

func (a *App) closeNavChoices() {
	a.navChoices = nil
	a.navChoicesDataSeq++
	a.navChoicesOpen = false
	a.navChoicesSource = ""
	a.navChoicesFallbackReason = ""
	a.navChoicesSelIdx = 0
	a.navChoicesFilter = "all"
	a.navChoicesQuery = ""
	a.navChoicesScroll.Y = 0
	a.navChoicesScrollToSel = false
}

func (a *App) smartJump(doc *engine.Document, offset int) {
	a.smartJumpAnchored(doc, offset, a.capturePointerAnchor(doc, offset))
}

func (a *App) smartJumpAnchored(doc *engine.Document, offset int, anchor popupAnchor) {
	if doc == nil || a.eng == nil {
		return
	}
	eng := a.eng
	key, _ := makeNavRequestKey("smart", doc, offset)
	actionZh, actionEn := "查找定义", "definition"
	ctx, cancel, seq, reused := a.beginNavRequestKeyed(key, anchor, actionZh, actionEn)
	if reused {
		return
	}
	smartDefFn := a.navSmartDefFn
	ctx = engine.WithNavPhaseCallback(ctx, func(phase engine.NavPhase) {
		a.postUI(func() {
			if a.eng != eng || seq != a.navSeq || a.navCancel == nil {
				return
			}
			a.navPendingPhase = phase
			a.navPendingLabel = a.formatPendingNavLabel(doc, phase, actionZh, actionEn)
			a.statusMsg = a.navPendingLabel
		})
	})
	go func() {
		defer cancel()
		var (
			res *engine.SmartNavResult
			err error
		)
		if smartDefFn != nil {
			res, err = smartDefFn(ctx, eng, doc, offset)
		} else {
			res, err = eng.SmartDefinitionAtOffset(ctx, doc, offset)
		}
		a.postUI(func() {
			if a.eng != eng || seq != a.navSeq {
				return
			}
			finalAnchor := anchor
			if a.navPendingAnchor.Valid {
				finalAnchor = a.navPendingAnchor
			}
			a.navCancel = nil
			a.clearPendingNavState()
			curTab := a.tabs[doc.AbsPath]
			if curTab == nil || curTab.doc != doc || doc.Buffer == nil || doc.Buffer.Version() != key.docVer {
				return
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := a.formatNavError(doc, err)
				line := doc.Buffer.Pos(max(0, min(offset, doc.Buffer.Len()))).Line + 1
				a.eng.LogAt("error", "Navigation", a.tr("跳转失败", "Navigation Failed"), err.Error(), doc.AbsPath, line)
				a.statusMsg = "Jump failed: " + msg
				a.notifyToastSilentLog(a.tr("跳转失败", "Navigation Failed"), msg, "warning")
				return
			}
			if res == nil {
				a.statusMsg = "未找到定义或实现"
				a.notifyToast(a.tr("未找到定义或实现", "No Definition Found"), filepath.Base(doc.RelPath), "info")
				return
			}
			if res.Confidence == engine.NavConfidenceCandidate {
				choices := res.Choices
				if len(choices) == 0 && res.Direct != nil {
					choices = []engine.NavChoice{{Location: *res.Direct, Kind: "def"}}
				}
				if len(choices) > 0 {
					a.openNavChoicesWithMeta(res.Symbol, false, choices, finalAnchor, res.Source, res.FallbackReason)
					a.statusMsg = fmt.Sprintf(a.tr("发现 %d 个候选位置", "Found %d candidate(s)"), len(choices))
					return
				}
			}
			if res.IsSelfDeclaration {
				if res.Source == engine.NavSourceAST && strings.HasSuffix(doc.RelPath, "_test.go") && isGoTestEntrySymbol(res.Symbol) {
					line0 := doc.Buffer.Pos(max(0, min(offset, doc.Buffer.Len()))).Line
					var msg string
					if a.hasGutterRunnerAtLine(curTab, line0) {
						msg = fmt.Sprintf(a.tr("测试入口 %s · 可点击左侧 ▶ 运行或调试", "Test entry %s · click gutter ▶ to run/debug"), res.Symbol)
					} else {
						msg = fmt.Sprintf(a.tr("当前位于测试函数声明 %s", "At test declaration %s"), res.Symbol)
					}
					a.statusMsg = msg
					a.showTransientStatus(msg)
					return
				}
				// GoLand ergonomics: Cmd+B / Cmd+Click at a symbol's own declaration shows Find Usages!
				// Reuse the already-resolved definition to avoid a redundant LSP Definition round-trip.
				var knownDefs []engine.LocationInfo
				if res.Direct != nil {
					knownDefs = []engine.LocationInfo{*res.Direct}
				}
				a.findUsagesAnchoredWithDefs(doc, offset, finalAnchor, knownDefs)
				return
			}
			if res.Direct != nil {
				a.closeNavChoices()
				a.pushHistory()
				prefix := "跳转到 "
				if res.ResolvedToImpl {
					prefix = "直达实现 "
				}
				a.statusMsg = fmt.Sprintf("%s%s:%d", prefix, res.Direct.RelPath, res.Direct.Line)
				a.navigateTo(res.Direct.Path, res.Direct.Line, res.Direct.Col)
				if res.Source == engine.NavSourceAST {
					a.showTransientStatus(a.formatASTFallbackStatus(res.FallbackReason))
				}
				return
			}
			if len(res.Choices) > 0 {
				a.openNavChoicesWithMeta(res.Symbol, false, res.Choices, finalAnchor, res.Source, res.FallbackReason)
				a.statusMsg = fmt.Sprintf("发现 %d 个接口实现", len(res.Choices))
				return
			}
			if res.StopReason != "" {
				a.statusMsg = res.StopReason
				a.showTransientStatus(res.StopReason)
				a.notifyToast(a.tr("未能定位定义", "Definition Not Found"), res.StopReason, "info")
				return
			}
			a.statusMsg = "未找到定义或实现"
			a.notifyToast(a.tr("未找到定义或实现", "No Definition Found"), filepath.Base(doc.RelPath), "info")
		})
	}()
}

func (a *App) jumpImplementations(doc *engine.Document, offset int) {
	a.jumpImplementationsAnchored(doc, offset, a.capturePointerAnchor(doc, offset))
}

func (a *App) jumpImplementationsAnchored(doc *engine.Document, offset int, anchor popupAnchor) {
	if doc == nil || a.eng == nil {
		return
	}
	eng := a.eng
	key, _ := makeNavRequestKey("impl", doc, offset)
	ctx, cancel, seq, reused := a.beginNavRequestKeyed(key, anchor, "查找实现", "implementations")
	if reused {
		return
	}
	go func() {
		defer cancel()
		res, err := eng.ImplementationChoicesAtOffset(ctx, doc, offset)
		a.postUI(func() {
			if a.eng != eng || seq != a.navSeq {
				return
			}
			finalAnchor := anchor
			if a.navPendingAnchor.Valid {
				finalAnchor = a.navPendingAnchor
			}
			a.navCancel = nil
			a.clearPendingNavState()
			curTab := a.tabs[doc.AbsPath]
			if curTab == nil || curTab.doc != doc || doc.Buffer == nil || doc.Buffer.Version() != key.docVer {
				return
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := a.formatNavError(doc, err)
				line := doc.Buffer.Pos(max(0, min(offset, doc.Buffer.Len()))).Line + 1
				a.eng.LogAt("error", "Navigation", a.tr("查找实现失败", "Implementation Lookup Failed"), err.Error(), doc.AbsPath, line)
				a.statusMsg = "Implementation: " + msg
				a.notifyToastSilentLog(a.tr("查找实现失败", "Implementation Lookup Failed"), msg, "warning")
				return
			}
			if res == nil || len(res.Choices) == 0 {
				a.statusMsg = "未找到接口实现或父级接口"
				a.notifyToast(a.tr("未找到接口实现或父级接口", "No Implementations or Interfaces Found"), filepath.Base(doc.RelPath), "info")
				return
			}
			if len(res.Choices) == 1 {
				a.closeNavChoices()
				a.pushHistory()
				loc := res.Choices[0].Location
				prefix := "直达实现 "
				if res.IsParentQuery || res.Choices[0].Kind == "interface" {
					prefix = "直达父级接口 "
				}
				a.statusMsg = fmt.Sprintf("%s%s:%d", prefix, loc.RelPath, loc.Line)
				a.navigateTo(loc.Path, loc.Line, loc.Col)
				return
			}
			a.openNavChoicesWithMeta(res.Symbol, res.IsParentQuery, res.Choices, finalAnchor, engine.NavSourceLSP, "")
			if res.IsParentQuery {
				a.statusMsg = fmt.Sprintf("发现 %d 个父级接口", len(res.Choices))
			} else {
				a.statusMsg = fmt.Sprintf("发现 %d 个接口实现", len(res.Choices))
			}
		})
	}()
}

func (a *App) jumpRawDefinition(doc *engine.Document, offset int) {
	a.jumpRawDefinitionAnchored(doc, offset, a.capturePointerAnchor(doc, offset))
}

func (a *App) jumpRawDefinitionAnchored(doc *engine.Document, offset int, anchor popupAnchor) {
	if doc == nil || a.eng == nil {
		return
	}
	eng := a.eng
	key, _ := makeNavRequestKey("raw", doc, offset)
	actionZh, actionEn := "查找声明", "declaration"
	ctx, cancel, seq, reused := a.beginNavRequestKeyed(key, anchor, actionZh, actionEn)
	if reused {
		return
	}
	rawDefFn := a.navRawDefFn
	ctx = engine.WithNavPhaseCallback(ctx, func(phase engine.NavPhase) {
		a.postUI(func() {
			if a.eng != eng || seq != a.navSeq || a.navCancel == nil {
				return
			}
			a.navPendingPhase = phase
			a.navPendingLabel = a.formatPendingNavLabel(doc, phase, actionZh, actionEn)
			a.statusMsg = a.navPendingLabel
		})
	})
	go func() {
		defer cancel()
		var (
			res *engine.SmartNavResult
			err error
		)
		if rawDefFn != nil {
			res, err = rawDefFn(ctx, eng, doc, offset)
		} else {
			res, err = eng.NavigateRawDefinitionAtOffset(ctx, doc, offset)
		}
		a.postUI(func() {
			if a.eng != eng || seq != a.navSeq {
				return
			}
			finalAnchor := anchor
			if a.navPendingAnchor.Valid {
				finalAnchor = a.navPendingAnchor
			}
			a.navCancel = nil
			a.clearPendingNavState()
			curTab := a.tabs[doc.AbsPath]
			if curTab == nil || curTab.doc != doc || doc.Buffer == nil || doc.Buffer.Version() != key.docVer {
				return
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := a.formatNavError(doc, err)
				line := doc.Buffer.Pos(max(0, min(offset, doc.Buffer.Len()))).Line + 1
				a.eng.LogAt("error", "Navigation", a.tr("跳转定义失败", "Definition Lookup Failed"), err.Error(), doc.AbsPath, line)
				a.statusMsg = "Definition: " + msg
				a.notifyToastSilentLog(a.tr("跳转定义失败", "Definition Lookup Failed"), msg, "warning")
				return
			}
			if res == nil {
				a.statusMsg = "未找到符号声明"
				a.notifyToast(a.tr("未找到符号声明", "No Declaration Found"), filepath.Base(doc.RelPath), "info")
				return
			}
			if res.Confidence == engine.NavConfidenceCandidate {
				choices := res.Choices
				if len(choices) == 0 && res.Direct != nil {
					choices = []engine.NavChoice{{Location: *res.Direct, Kind: "def"}}
				}
				if len(choices) > 0 {
					a.openNavChoicesWithMeta(res.Symbol, false, choices, finalAnchor, res.Source, res.FallbackReason)
					a.statusMsg = fmt.Sprintf(a.tr("发现 %d 个候选位置", "Found %d candidate(s)"), len(choices))
					return
				}
			}
			if res.IsSelfDeclaration && res.Source == engine.NavSourceAST && strings.HasSuffix(doc.RelPath, "_test.go") && isGoTestEntrySymbol(res.Symbol) {
				line0 := doc.Buffer.Pos(max(0, min(offset, doc.Buffer.Len()))).Line
				var msg string
				if a.hasGutterRunnerAtLine(curTab, line0) {
					msg = fmt.Sprintf(a.tr("测试入口 %s · 可点击左侧 ▶ 运行或调试", "Test entry %s · click gutter ▶ to run/debug"), res.Symbol)
				} else {
					msg = fmt.Sprintf(a.tr("当前位于测试函数声明 %s", "At test declaration %s"), res.Symbol)
				}
				a.statusMsg = msg
				a.showTransientStatus(msg)
				return
			}
			if res.Direct != nil {
				a.closeNavChoices()
				a.pushHistory()
				a.statusMsg = fmt.Sprintf("跳转到 %s:%d", res.Direct.RelPath, res.Direct.Line)
				a.navigateTo(res.Direct.Path, res.Direct.Line, res.Direct.Col)
				if res.Source == engine.NavSourceAST {
					a.showTransientStatus(a.formatASTFallbackStatus(res.FallbackReason))
				}
				return
			}
			if len(res.Choices) > 0 {
				a.openNavChoicesWithMeta(res.Symbol, false, res.Choices, finalAnchor, res.Source, res.FallbackReason)
				a.statusMsg = fmt.Sprintf(a.tr("发现 %d 个候选位置", "Found %d candidate(s)"), len(res.Choices))
				return
			}
			if res.StopReason != "" {
				a.statusMsg = res.StopReason
				a.showTransientStatus(res.StopReason)
				a.notifyToast(a.tr("未能定位定义", "Definition Not Found"), res.StopReason, "info")
				return
			}
			a.statusMsg = "未找到符号声明"
			a.notifyToast(a.tr("未找到符号声明", "No Declaration Found"), filepath.Base(doc.RelPath), "info")
		})
	}()
}

func (a *App) pushHistory() {
	tab := a.currentTab()
	if tab == nil {
		return
	}
	pos := tab.editor.CursorPos()
	entry := navEntry{absPath: tab.doc.AbsPath, line: pos.Line + 1, col: pos.Col + 1}
	if n := len(a.navBack); n > 0 && a.navBack[n-1] == entry {
		return
	}
	a.navBack = append(a.navBack, entry)
	if len(a.navBack) > 50 {
		a.navBack = a.navBack[len(a.navBack)-50:]
	}
	a.navForward = nil
}

func (a *App) goBack() {
	if len(a.navBack) == 0 {
		return
	}
	if tab := a.currentTab(); tab != nil {
		pos := tab.editor.CursorPos()
		a.navForward = append(a.navForward, navEntry{absPath: tab.doc.AbsPath, line: pos.Line + 1, col: pos.Col + 1})
	}
	last := a.navBack[len(a.navBack)-1]
	a.navBack = a.navBack[:len(a.navBack)-1]
	a.navigatingHistory = true
	a.navigateTo(last.absPath, last.line, last.col)
	a.navigatingHistory = false
}

func (a *App) goForward() {
	if len(a.navForward) == 0 {
		return
	}
	if tab := a.currentTab(); tab != nil {
		pos := tab.editor.CursorPos()
		a.navBack = append(a.navBack, navEntry{absPath: tab.doc.AbsPath, line: pos.Line + 1, col: pos.Col + 1})
	}
	next := a.navForward[len(a.navForward)-1]
	a.navForward = a.navForward[:len(a.navForward)-1]
	a.navigatingHistory = true
	a.navigateTo(next.absPath, next.line, next.col)
	a.navigatingHistory = false
}

func (a *App) areAncestorsExpanded(relPath string) bool {
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" || strings.HasPrefix(rel, "..") || strings.Contains(rel, "!/") {
		return true
	}
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." || dir == "" {
		return true
	}
	accum := ""
	for _, part := range strings.Split(dir, "/") {
		if part == "" {
			continue
		}
		if accum == "" {
			accum = part
		} else {
			accum += "/" + part
		}
		if !a.expandedDirs[accum] {
			return false
		}
	}
	return true
}

func (a *App) navigateTo(absPath string, line, col int) {
	tab, err := a.ensureTab(absPath)
	if err != nil {
		a.statusMsg = err.Error()
		return
	}
	// Fast path for same-file jumps: avoid openFileTab's tree reveal smooth-scroll
	// animation and LSP hot-tab churn when the target file is already active in editor view.
	sameActive := tab.doc.AbsPath == a.activeAbs &&
		a.page == 0 &&
		a.activeDiffKey == "" &&
		a.plugins.activeTabKey == "" &&
		a.pr.activeTabKey == ""
	if !sameActive {
		a.openFileTab(tab.doc.AbsPath)
		a.page = 0
	} else {
		a.suppressAutoFocusAbs = ""
		if a.provisionalAbs == tab.doc.AbsPath {
			a.provisionalAbs = ""
		}
		if a.cfg.AutoFollowTree && !a.areAncestorsExpanded(tab.doc.RelPath) {
			a.revealFileInTree(tab.doc.RelPath)
		}
	}
	if line < 1 {
		line = 1
	}
	if col < 1 {
		col = 1
	}
	tab.editor.GoTo(editor.Pos{Line: line - 1, Col: col - 1})
}

func (a *App) applyFormatterConfig(eng *engine.Engine) {
	if eng == nil {
		return
	}
	eng.SetFormatterConfig(engine.FormatterConfig{
		Formatters:      a.cfg.Formatters,
		OrganizeImports: a.cfg.FormatOrganizeImports,
	})
}

func (a *App) scheduleLSPSync(doc *engine.Document) {
	if doc == nil {
		return
	}
	if t, ok := a.tabs[doc.AbsPath]; ok && t != nil && t.editor != nil {
		pos := t.editor.CursorPos()
		a.lastEditLoc = &navEntry{absPath: doc.AbsPath, line: pos.Line + 1, col: pos.Col + 1}
	}
	mode := a.cfg.EffectiveAutoSaveMode()
	delay := time.Duration(a.cfg.EffectiveAutoSaveDelayMs()) * time.Millisecond
	scheduledVer := doc.Buffer.Version()
	expectedOrigin := doc.Origin()
	eng := a.eng
	fmtBeforeSave := a.cfg.FmtOnSave && a.cfg.FmtOnAutoSave

	a.syncMu.Lock()
	if t, ok := a.syncTimers[doc.AbsPath]; ok {
		t.Stop()
	}
	a.syncTimers[doc.AbsPath] = time.AfterFunc(220*time.Millisecond, func() {
		if eng == nil || doc.IsDetached() {
			return
		}
		if expectedOrigin.OpenGeneration != 0 {
			if curOrig, ok := eng.DocumentOriginForPath(doc.AbsPath); !ok || curOrig.OpenGeneration != expectedOrigin.OpenGeneration {
				return
			}
		}
		eng.SyncDocument(doc)
	})
	if t, ok := a.autoSaveTimers[doc.AbsPath]; ok {
		t.Stop()
		delete(a.autoSaveTimers, doc.AbsPath)
	}
	if mode == "afterDelay" && !doc.Meta().BinaryFile && !doc.Meta().LargeFile {
		a.autoSaveTimers[doc.AbsPath] = time.AfterFunc(delay, func() {
			a.autoSaveDocumentWithOrigin(eng, doc, expectedOrigin, scheduledVer, fmtBeforeSave)
		})
	}
	a.syncMu.Unlock()
}

// setWindow installs the live native window under winMu before hooks/watchers fire.
func (a *App) setWindow(w *mygo.Window) {
	a.winMu.Lock()
	a.win = w
	if w != nil {
		a.hasLiveWindow.Store(true)
		a.winClosed.Store(false)
	}
	a.winMu.Unlock()
}

// markWindowClosed marks the native window closed and drops the window reference
// under winMu so in-flight background callbacks cannot race with teardown.
func (a *App) markWindowClosed() {
	a.winClosed.Store(true)
	a.winMu.Lock()
	a.win = nil
	a.winMu.Unlock()
}

// windowID returns the stable per-window Hub ownership ID shared with windows.go.
func (a *App) windowID() string {
	return a.hubWindowID()
}

// windowSnapshot returns the live native window safely from any goroutine.
func (a *App) windowSnapshot() *mygo.Window {
	if a.winClosed.Load() {
		return nil
	}
	a.winMu.RLock()
	w := a.win
	a.winMu.RUnlock()
	return w
}

// isHeadless reports whether App is running in a headless unit test (never attached
// to a real native window). Once a real window has been attached, isHeadless stays
// false even after window closure so background goroutines never execute UI mutations
// directly off the main thread.
func (a *App) isHeadless() bool {
	if a.hasLiveWindow.Load() || a.winClosed.Load() {
		return false
	}
	a.winMu.RLock()
	headless := a.win == nil
	a.winMu.RUnlock()
	return headless
}

// activeEngine returns the current workspace Engine safely from any goroutine.
func (a *App) activeEngine() *engine.Engine {
	a.engMu.RLock()
	eng := a.eng
	a.engMu.RUnlock()
	return eng
}

// setEngine swaps the active workspace Engine under engMu (called on the UI thread).
func (a *App) setEngine(eng *engine.Engine) {
	a.engMu.Lock()
	a.eng = eng
	a.engMu.Unlock()
}

// setTestPostUIHook installs or clears testPostUIHook under winMu so tests
// never race with background goroutines calling postUI.
func (a *App) setTestPostUIHook(fn func(func())) {
	a.winMu.Lock()
	a.testPostUIHook = fn
	a.winMu.Unlock()
}

// postUI safely schedules fn on the MyGo window UI thread, dropping the
// callback cleanly if the window has already been closed.
func (a *App) postUI(fn func()) {
	if fn == nil || a.winClosed.Load() {
		return
	}
	a.winMu.RLock()
	w := a.win
	hook := a.testPostUIHook
	a.winMu.RUnlock()
	if w != nil {
		w.Update(func() {
			if a.winClosed.Load() {
				return
			}
			fn()
		})
	} else if hook != nil {
		hook(func() {
			if a.winClosed.Load() {
				return
			}
			fn()
		})
	}
}

// cleanupPerAppCaches removes all package-level map entries keyed by a so
// closing secondary workspace windows never leaks the *App object graph.
func (a *App) cleanupPerAppCaches() {
	diffScrollMu.Lock()
	for k := range diffScrollMap {
		if k.app == a {
			delete(diffScrollMap, k)
		}
	}
	diffScrollMu.Unlock()

	legacyDiffTabMu.Lock()
	delete(legacyDiffTabMap, a)
	legacyDiffTabMu.Unlock()

	treeMemoMu.Lock()
	delete(treeMemos, a)
	treeMemoMu.Unlock()

	gitLogStateMu.Lock()
	if st := gitLogStates[a]; st != nil {
		if st.refreshCancel != nil {
			st.refreshCancel()
			st.refreshCancel = nil
		}
		if st.stage2Cancel != nil {
			st.stage2Cancel()
			st.stage2Cancel = nil
		}
		st.refreshRunning = false
		st.refreshStage1Done = false
		st.refreshPending = false
		st.refreshRepo = nil
		if st.searchTimer != nil {
			st.searchTimer.Stop()
			st.searchTimer = nil
		}
		if st.watcherRefreshTimer != nil {
			st.watcherRefreshTimer.Stop()
			st.watcherRefreshTimer = nil
		}
	}
	delete(gitLogStates, a)
	gitLogStateMu.Unlock()

	deleteGitPushState(a)

	branchPickerStateMu.Lock()
	delete(branchPickerStates, a)
	branchPickerStateMu.Unlock()

	gitOpMu.Lock()
	delete(gitOpTrackers, a)
	gitOpMu.Unlock()

	ideaMergeStateMu.Lock()
	delete(ideaMergeStates, a)
	ideaMergeStateMu.Unlock()

	searchTreeMu.Lock()
	delete(searchTreeCollapsed, a)
	searchTreeMu.Unlock()

	a.cancelAllAgentOps()
	a.cancelAllDelegations()
	if a.agents.hubUnsub != nil {
		unsub := a.agents.hubUnsub
		a.agents.hubUnsub = nil
		unsub()
	}
	winRegMu.Lock()
	hubWinID := windowHubIDs[a]
	delete(windowHubIDs, a)
	winRegMu.Unlock()
	if hubWinID != "" {
		a.appHub().UnregisterWindow(hubWinID)
	}
}

func (a *App) stopAllTimers() {
	a.cancelAllAgentOps()
	a.cancelAllDelegations()
	a.cancelDocCommentReplies()
	a.flushDocComments(a.docComments.shown)
	a.cancelAttachmentPick()
	a.cancelVoice()
	a.cancelPendingNav()
	a.transientStatusSeq++
	if a.transientStatusTimer != nil {
		a.transientStatusTimer.Stop()
		a.transientStatusTimer = nil
	}
	a.transientStatusMsg = ""
	a.resolveLSPMessageRequest("", false)
	for _, t := range a.tabs {
		if t != nil {
			if t.docHighlightTimer != nil {
				t.docHighlightTimer.Stop()
				t.docHighlightTimer = nil
			}
			if t.ifaceMarksTimer != nil {
				t.ifaceMarksTimer.Stop()
				t.ifaceMarksTimer = nil
			}
			if t.ifaceMarksCancel != nil {
				t.ifaceMarksCancel()
				t.ifaceMarksCancel = nil
			}
		}
	}
	a.usagesSeq++
	if a.usagesCancel != nil {
		a.usagesCancel()
		a.usagesCancel = nil
	}
	a.cancelPendingPeek()
	a.searchSeq++
	if a.searchCancel != nil {
		a.searchCancel()
		a.searchCancel = nil
	}
	if a.testCancel != nil {
		a.testCancel()
		a.testCancel = nil
	}
	if a.depsActionCancel != nil {
		a.depsActionCancel()
		a.depsActionCancel = nil
	}
	a.depsSeq++
	a.extLibsSeq++
	a.renameSeq++
	a.clearFIMGhost()
	a.closeInlineAIEdit()
	a.syncMu.Lock()
	if a.startupUpdateTimer != nil {
		a.startupUpdateTimer.Stop()
		a.startupUpdateTimer = nil
	}
	if a.goplsBgTimer != nil {
		a.goplsBgTimer.Stop()
		a.goplsBgTimer = nil
	}
	if a.toolchainDebounceTimer != nil {
		a.toolchainDebounceTimer.Stop()
		a.toolchainDebounceTimer = nil
	}
	a.toolchainDirty = false
	a.goplsBgDeferredByDebug = false
	for k, t := range a.syncTimers {
		t.Stop()
		delete(a.syncTimers, k)
	}
	for k, t := range a.autoSaveTimers {
		t.Stop()
		delete(a.autoSaveTimers, k)
	}
	a.syncMu.Unlock()
	a.stopGitAutoFetch()
	gitLogStateMu.Lock()
	if st := gitLogStates[a]; st != nil {
		if st.refreshCancel != nil {
			st.refreshCancel()
			st.refreshCancel = nil
		}
		if st.stage2Cancel != nil {
			st.stage2Cancel()
			st.stage2Cancel = nil
		}
		st.refreshRunning = false
		st.refreshStage1Done = false
		st.refreshPending = false
		st.refreshRepo = nil
		if st.watcherRefreshTimer != nil {
			st.watcherRefreshTimer.Stop()
			st.watcherRefreshTimer = nil
		}
	}
	gitLogStateMu.Unlock()
}

// maybeAutoSaveOnFocusLeave saves dirty buffers when AutoSaveMode is "onFocusChange".
// Passing a non-empty absPath saves only that tab (on tab switch); passing "" flushes
// all dirty open tabs (on window blur).
func (a *App) maybeAutoSaveOnFocusLeave(absPath string) {
	if a.cfg.EffectiveAutoSaveMode() != "onFocusChange" {
		return
	}
	var docs []*engine.Document
	if absPath != "" {
		if tab, ok := a.tabs[absPath]; ok && tab != nil && tab.doc != nil && tab.doc.Buffer.Modified() && !tab.doc.Meta().BinaryFile && !tab.doc.Meta().LargeFile {
			docs = append(docs, tab.doc)
		}
	} else {
		seen := make(map[string]bool, len(a.openOrder)+len(a.diffTabs))
		for _, abs := range a.openOrder {
			if tab, ok := a.tabs[abs]; ok && tab != nil && tab.doc != nil && tab.doc.Buffer.Modified() && !tab.doc.Meta().BinaryFile && !tab.doc.Meta().LargeFile {
				docs = append(docs, tab.doc)
				seen[tab.doc.AbsPath] = true
			}
		}
		for _, dt := range a.diffTabs {
			if dt != nil && dt.EditDoc != nil && dt.EditDoc.Buffer.Modified() && !dt.EditDoc.Meta().BinaryFile && !dt.EditDoc.Meta().LargeFile && !seen[dt.EditDoc.AbsPath] {
				docs = append(docs, dt.EditDoc)
				seen[dt.EditDoc.AbsPath] = true
			}
		}
	}
	if len(docs) == 0 {
		return
	}
	eng := a.eng
	fmtBeforeSave := a.cfg.FmtOnSave && a.cfg.FmtOnAutoSave
	if a.isHeadless() {
		// Deterministic synchronous path for headless tests.
		for _, d := range docs {
			a.autoSaveDocumentWithOrigin(eng, d, d.Origin(), d.Buffer.Version(), fmtBeforeSave)
		}
		return
	}
	for _, d := range docs {
		doc := d
		origin := doc.Origin()
		ver := doc.Buffer.Version()
		go a.autoSaveDocumentWithOrigin(eng, doc, origin, ver, fmtBeforeSave)
	}
}

func (a *App) autoSaveDocument(doc *engine.Document, expectedVer uint64) {
	if doc == nil {
		return
	}
	a.autoSaveDocumentWithOrigin(a.activeEngine(), doc, doc.Origin(), expectedVer, a.cfg.FmtOnSave && a.cfg.FmtOnAutoSave)
}

func (a *App) autoSaveDocumentWith(eng *engine.Engine, doc *engine.Document, expectedVer uint64, fmtBeforeSave bool) {
	if doc == nil {
		return
	}
	a.autoSaveDocumentWithOrigin(eng, doc, doc.Origin(), expectedVer, fmtBeforeSave)
}

func (a *App) autoSaveDocumentWithOrigin(eng *engine.Engine, doc *engine.Document, expectedOrigin engine.DocumentOrigin, expectedVer uint64, fmtBeforeSave bool) {
	if eng == nil || doc == nil || doc.IsDetached() || doc.Meta().BinaryFile || doc.Meta().LargeFile || !doc.Buffer.Modified() {
		return
	}
	if expectedOrigin.OpenGeneration != 0 && doc.OpenGeneration() != expectedOrigin.OpenGeneration {
		return
	}
	if expectedVer != 0 && doc.Buffer.Version() != expectedVer {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Optionally format before saving during auto-save; if formatting fails (e.g.
	// incomplete syntax while user paused mid-edit), still save safely without errors.
	// Never format a document whose open generation or root origin already drifted.
	if fmtBeforeSave {
		if !doc.IsDetached() {
			if curOrig, ok := eng.DocumentOriginForPath(doc.AbsPath); ok && (expectedOrigin.OpenGeneration == 0 || curOrig.OpenGeneration == expectedOrigin.OpenGeneration) {
				_, _ = eng.FormatDocument(ctx, doc)
			}
		}
	}
	if err := eng.SaveFileWithOrigin(ctx, doc.AbsPath, expectedOrigin); err != nil {
		if errors.Is(err, engine.ErrDocumentOriginDrifted) || errors.Is(err, engine.ErrDocumentDetached) {
			relPath := doc.RelPath
			a.postUI(func() {
				if a.eng != eng {
					return
				}
				msg := a.tr("项目根身份已变更，已阻止将旧缓冲自动保存到新项目：", "Workspace root changed; blocked auto-save of stale buffer onto replacement project: ") + relPath
				a.statusMsg = msg
				a.notifyToast(a.tr("自动保存已拦截", "Auto-Save Blocked"), msg, "warning")
			})
		}
		return
	}
	a.postUI(func() {
		if a.eng != eng {
			return
		}
		if strings.EqualFold(filepath.Base(doc.AbsPath), ".editorconfig") {
			a.editorConfigGen++
		}
		a.markManifestDirtyIfApplicable(doc.AbsPath)
		a.refreshGit()
	})
}

func (a *App) currentTab() *editorTab {
	if a.activeAbs == "" {
		return nil
	}
	tab, ok := a.tabs[a.activeAbs]
	if ok {
		return tab
	}
	tab, err := a.ensureTab(a.activeAbs)
	if err != nil {
		return nil
	}
	return tab
}

func (a *App) activePalette(c *ui.Context) theme.Palette {
	sysDark := c.Theme().Dark
	// Preserve direct programmatic overrides (e.g. unit tests / legacy command palette).
	if a.cfg.Theme != "" && a.cfg.Theme != a.lastSyncedTheme {
		return theme.Resolve(a.cfg.Theme, sysDark)
	}
	return theme.Resolve(theme.ID(a.cfg.EffectiveTheme(sysDark)), sysDark)
}

func (a *App) setThemeMode(mode string) {
	a.cfg.ThemeMode = mode
	switch mode {
	case "light":
		a.cfg.Theme = theme.ID(a.cfg.LightTheme)
	case "dark":
		a.cfg.Theme = theme.ID(a.cfg.DarkTheme)
	default:
		a.cfg.ThemeMode = "system"
		a.cfg.Theme = theme.System
	}
	a.lastSyncedTheme = a.cfg.Theme
	if a.win != nil {
		syncNativeThemeSource(a.cfg)
		_ = a.win.SetBackgroundColor(windowBackgroundColorForConfig(a.cfg))
	}
	a.saveEvenIfSame("theme")
	a.saveEvenIfSame("theme_mode")
	a.persistSettings()
}

func (a *App) resetThemes() {
	a.saveEvenIfSame("light_theme")
	a.saveEvenIfSame("dark_theme")
	a.cfg.LightTheme = string(theme.Light)
	a.cfg.DarkTheme = string(theme.Dark)
	a.setThemeMode("system")
}

func (a *App) selectTheme(id theme.ID, dark bool) {
	a.saveEvenIfSame("theme")
	a.saveEvenIfSame("theme_mode")
	if dark {
		a.saveEvenIfSame("dark_theme")
		a.cfg.DarkTheme = string(id)
		if a.cfg.ThemeMode == "light" {
			a.cfg.ThemeMode = "dark"
		}
	} else {
		a.saveEvenIfSame("light_theme")
		a.cfg.LightTheme = string(id)
		if a.cfg.ThemeMode == "dark" {
			a.cfg.ThemeMode = "light"
		}
	}
	if a.cfg.ThemeMode != "system" {
		a.cfg.Theme = id
	} else {
		a.cfg.Theme = theme.System
	}
	a.lastSyncedTheme = a.cfg.Theme
	if a.win != nil {
		syncNativeThemeSource(a.cfg)
		_ = a.win.SetBackgroundColor(windowBackgroundColorForConfig(a.cfg))
	}
	a.persistSettings()
}

func (a *App) notifyToast(title, desc, kind string) {
	if a.eng != nil && (kind == "error" || kind == "warning") {
		lvl := "warn"
		if kind == "error" {
			lvl = "error"
		}
		a.eng.Log(lvl, "IDE", title, desc)
	}
	a.notifyToastSilentLog(title, desc, kind)
}

func (a *App) notifyToastSilentLog(title, desc, kind string) {
	timeout := 3500 * time.Millisecond
	var onAction func()
	if kind == "error" || kind == "warning" {
		timeout = 5000 * time.Millisecond
		if a.eng != nil {
			onAction = func() {
				a.openLogsPanel("errors")
			}
		}
	}
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		Title:       title,
		Description: desc,
		Type:        kind,
		Timeout:     timeout,
		OnAction:    onAction,
	})
}

func (a *App) openBottomDock(tab int) {
	a.showBottom = true
	a.bottomTab = tab
	if !a.cfg.PanelDockRight {
		a.showGitLog = false
		a.gitLogMax = false
	}
}

func (a *App) openGitLogDock() {
	a.showGitLog = true
	if !a.cfg.PanelDockRight {
		a.showBottom = false
		a.panelMax = false
	}
}

func (a *App) openTerminalPanel() {
	a.openBottomDock(bottomTerminal)
}

func (a *App) toggleGitLogPanel() {
	if a.showGitLog {
		a.showGitLog = false
		a.gitLogMax = false
		return
	}
	a.openGitLogPanel()
}

func (a *App) openGitLogPanel() {
	a.openGitLogDock()
	a.refreshGit()
	a.maybeAutoFetchOnGitLogOpen()
}

func (a *App) openFileHistory(relPath string) {
	if a.eng != nil && a.eng.IsMultiRoot() {
		a.withFileRepository(relPath, a.openRepoHistory)
		return
	}
	a.openRepoHistory(filepath.ToSlash(relPath))
}

func (a *App) openRepoHistory(rel string) {
	a.gitCompareTarget = ""
	a.gitCompareSide = ""
	a.gitCompareResult = nil
	a.gitLogPathFilter = rel
	a.openGitLogDock()
	a.refreshGitLogOnly()
}

func (a *App) activeDiffTab() *diffTab {
	if a.activeDiffKey == "" {
		return nil
	}
	for _, dt := range a.diffTabs {
		if dt.Key == a.activeDiffKey {
			return dt
		}
	}
	return nil
}

func (a *App) closeDiffTab(key string) {
	for i, dt := range a.diffTabs {
		if dt.Key == key {
			a.diffTabs = slices.Delete(a.diffTabs, i, i+1)
			if a.activeDiffKey == key {
				if len(a.diffTabs) > 0 {
					next := i
					if next >= len(a.diffTabs) {
						next = len(a.diffTabs) - 1
					}
					a.activeDiffKey = a.diffTabs[next].Key
				} else {
					a.activeDiffKey = ""
					a.page = 0
				}
			}
			return
		}
	}
}

const previewDiffTabKey = "diff:__preview__"

func (a *App) isPreviewWorkingDiffShowing(relPath string, staged bool) bool {
	dt := a.activeDiffTab()
	return dt != nil && dt.Key == previewDiffTabKey && dt.Kind == diffTabFile && dt.RelPath == filepath.ToSlash(relPath) && dt.Staged == staged
}

func (a *App) isPreviewDiffShowing(commitFullSHA, relPath string) bool {
	dt := a.activeDiffTab()
	return dt != nil && dt.Key == previewDiffTabKey && dt.Kind == diffTabCommitFile && dt.CommitSHA == commitFullSHA && dt.RelPath == filepath.ToSlash(relPath)
}

func (a *App) pinPreviewDiffTab(dt *diffTab) {
	if dt == nil || dt.Key != previewDiffTabKey {
		return
	}
	var pinnedKey string
	switch dt.Kind {
	case diffTabFile:
		pinnedKey = "diff:" + dt.RelPath
		if dt.Staged {
			pinnedKey = "diff-staged:" + dt.RelPath
		}
	case diffTabCommitFile:
		pinnedKey = "diff:commitfile:" + dt.CommitSHA + ":" + dt.RelPath
	default:
		return
	}
	// If another pinned tab with the exact same key already exists, remove the duplicate preview tab.
	for i, existing := range a.diffTabs {
		if existing != dt && existing.Key == pinnedKey {
			for j, cand := range a.diffTabs {
				if cand == dt {
					a.diffTabs = append(a.diffTabs[:j], a.diffTabs[j+1:]...)
					break
				}
			}
			_ = i
			a.activeDiffKey = existing.Key
			return
		}
	}
	dt.Key = pinnedKey
	a.activeDiffKey = pinnedKey
}

func (a *App) openDiffTab(relPath string, staged bool) {
	a.openDiffTabInternal(relPath, staged, false)
}

func (a *App) openDiffTabPinned(relPath string, staged bool) {
	a.openDiffTabInternal(relPath, staged, true)
}

func (a *App) openDiffTabInternal(relPath string, staged, pinned bool) {
	rel := filepath.ToSlash(relPath)
	if rel == "" {
		return
	}
	pinnedKey := "diff:" + rel
	if staged {
		pinnedKey = "diff-staged:" + rel
	}
	var target *diffTab
	for _, dt := range a.diffTabs {
		if dt.Key == pinnedKey {
			target = dt
			break
		}
	}
	title := filepath.Base(rel) + " · " + a.tr("差异", "Diff")
	if staged {
		title = filepath.Base(rel) + " · " + a.tr("已暂存", "Staged")
	}
	if target == nil && !pinned {
		// IDEA-style reusable preview Diff tab: single-clicking through 40+ changed files
		// updates ONE preview tab instead of cluttering the editor tab bar.
		for _, dt := range a.diffTabs {
			if dt.Key == previewDiffTabKey {
				if dt.Kind == diffTabFile && dt.RelPath == rel && dt.Staged == staged {
					target = dt
					break
				}
				// Never discard unsaved edits in a live-editable diff tab; auto-pin it first.
				if dt.EditDoc != nil && dt.EditDoc.Buffer.Modified() {
					a.pinPreviewDiffTab(dt)
					break
				}
				dt.Kind = diffTabFile
				dt.Title = title
				dt.RelPath = rel
				dt.OldPath = ""
				dt.Staged = staged
				dt.CommitSHA = ""
				dt.CommitShort = ""
				dt.ParentSHA = ""
				dt.ParentShort = ""
				dt.CommitSubject = ""
				dt.Result = nil
				dt.EditDiff = nil
				dt.EditDoc = nil
				dt.EditBaseText = ""
				dt.EditBaseSource = ""
				dt.FocusHunk = 0
				dt.ExpandedGaps = make(map[string]bool)
				dt.SelectedLines = make(map[string]map[int]bool)
				dt.Loading = true
				target = dt
				break
			}
		}
	}
	if target == nil {
		key := previewDiffTabKey
		if pinned {
			key = pinnedKey
		}
		target = &diffTab{
			Key:           key,
			Kind:          diffTabFile,
			Title:         title,
			RelPath:       rel,
			Staged:        staged,
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
			Loading:       true,
		}
		a.diffTabs = append(a.diffTabs, target)
	} else if pinned && target.Key == previewDiffTabKey {
		a.pinPreviewDiffTab(target)
	}
	a.activeDiffKey = target.Key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.gitDiffRelPath = rel
	a.gitDiffStaged = staged
	a.page = 1
	a.loadGitDiffIntoTab(target)
}

func (a *App) openAllChangesDiffTab(staged bool) {
	key := "diff:all"
	title := a.tr("所有更改", "All Changes")
	if staged {
		key = "diff:all-staged"
		title = a.tr("已暂存更改", "Staged Changes")
	}
	var target *diffTab
	for _, dt := range a.diffTabs {
		if dt.Key == key {
			target = dt
			break
		}
	}
	if target == nil {
		target = &diffTab{
			Key:           key,
			Kind:          diffTabAllChanges,
			Title:         title,
			Staged:        staged,
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
			Loading:       true,
		}
		a.diffTabs = append(a.diffTabs, target)
	}
	a.activeDiffKey = target.Key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 1
	a.loadGitDiffIntoTab(target)
}

func (a *App) openStashDiffTab(stashRef string) {
	if stashRef == "" {
		return
	}
	key := "diff:stash:" + stashRef
	var target *diffTab
	for _, dt := range a.diffTabs {
		if dt.Key == key {
			target = dt
			break
		}
	}
	if target == nil {
		target = &diffTab{
			Key:           key,
			Kind:          diffTabStash,
			Title:         a.tr("储藏", "Stash") + " · " + stashRef,
			StashRef:      stashRef,
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
			Loading:       true,
		}
		a.diffTabs = append(a.diffTabs, target)
	}
	a.activeDiffKey = target.Key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 1
	a.loadGitDiffIntoTab(target)
}

func (a *App) openCompareRefsDiffTab(baseRef, targetRef string) {
	baseRef = strings.TrimSpace(baseRef)
	targetRef = strings.TrimSpace(targetRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	if targetRef == "" {
		return
	}
	key := "diff:cmpref:" + baseRef + ".." + targetRef
	var target *diffTab
	for _, dt := range a.diffTabs {
		if dt.Key == key {
			target = dt
			break
		}
	}
	if target == nil {
		target = &diffTab{
			Key:           key,
			Kind:          diffTabCompareRefs,
			Title:         baseRef + " ↔ " + targetRef,
			CompareBase:   baseRef,
			CompareTarget: targetRef,
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
			Loading:       true,
		}
		a.diffTabs = append(a.diffTabs, target)
	}
	a.activeDiffKey = target.Key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 1
	a.loadGitDiffIntoTab(target)
}

func (a *App) openCommitFileDiffTab(sha, shortSHA, parentSHA, subject, relPath, oldPath string) {
	a.openCommitFileDiffTabInternal(sha, shortSHA, parentSHA, subject, relPath, oldPath, false)
}

func (a *App) openCommitFileDiffTabPinned(sha, shortSHA, parentSHA, subject, relPath, oldPath string) {
	a.openCommitFileDiffTabInternal(sha, shortSHA, parentSHA, subject, relPath, oldPath, true)
}

func (a *App) openCommitFileDiffTabInternal(sha, shortSHA, parentSHA, subject, relPath, oldPath string, pinned bool) {
	sha = strings.TrimSpace(sha)
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	oldP := filepath.ToSlash(strings.TrimSpace(oldPath))
	if sha == "" || rel == "" {
		return
	}
	if shortSHA == "" {
		shortSHA = shortCommitHash(sha)
	}
	parentSHA = strings.TrimSpace(parentSHA)
	parentShort := ""
	if parentSHA != "" {
		parentShort = shortCommitHash(parentSHA)
	}
	pinnedKey := "diff:commitfile:" + sha + ":" + rel
	var target *diffTab
	for _, dt := range a.diffTabs {
		if dt.Key == pinnedKey {
			target = dt
			break
		}
	}
	if target == nil && !pinned {
		for _, dt := range a.diffTabs {
			if dt.Key == previewDiffTabKey {
				if dt.Kind == diffTabCommitFile && dt.CommitSHA == sha && dt.RelPath == rel {
					target = dt
					break
				}
				if dt.EditDoc != nil && dt.EditDoc.Buffer.Modified() {
					a.pinPreviewDiffTab(dt)
					break
				}
				dt.Kind = diffTabCommitFile
				dt.Title = filepath.Base(rel) + " @ " + shortSHA
				dt.RelPath = rel
				dt.OldPath = oldP
				dt.Staged = false
				dt.CommitSHA = sha
				dt.CommitShort = shortSHA
				dt.ParentSHA = parentSHA
				dt.ParentShort = parentShort
				dt.CommitSubject = strings.TrimSpace(subject)
				dt.Result = nil
				dt.EditDiff = nil
				dt.EditDoc = nil
				dt.EditBaseText = ""
				dt.EditBaseSource = ""
				dt.FocusHunk = 0
				dt.ExpandedGaps = make(map[string]bool)
				dt.SelectedLines = make(map[string]map[int]bool)
				dt.Loading = true
				target = dt
				break
			}
		}
	}
	if target == nil {
		key := previewDiffTabKey
		if pinned {
			key = pinnedKey
		}
		target = &diffTab{
			Key:           key,
			Kind:          diffTabCommitFile,
			Title:         filepath.Base(rel) + " @ " + shortSHA,
			RelPath:       rel,
			OldPath:       oldP,
			CommitSHA:     sha,
			CommitShort:   shortSHA,
			ParentSHA:     parentSHA,
			ParentShort:   parentShort,
			CommitSubject: strings.TrimSpace(subject),
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
			Loading:       true,
		}
		a.diffTabs = append(a.diffTabs, target)
	} else {
		if target.OldPath == "" && oldP != "" {
			target.OldPath = oldP
		}
		if target.ParentSHA == "" && parentSHA != "" {
			target.ParentSHA = parentSHA
			target.ParentShort = parentShort
		}
		if target.CommitSubject == "" && strings.TrimSpace(subject) != "" {
			target.CommitSubject = strings.TrimSpace(subject)
		}
		if pinned && target.Key == previewDiffTabKey {
			a.pinPreviewDiffTab(target)
		}
	}
	a.activeDiffKey = target.Key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 1
	a.loadGitDiffIntoTab(target)
}

func (a *App) openCommitDiffTab(sha, shortSHA, parentSHA, subject string) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return
	}
	if shortSHA == "" {
		shortSHA = shortCommitHash(sha)
	}
	parentSHA = strings.TrimSpace(parentSHA)
	parentShort := ""
	if parentSHA != "" {
		parentShort = shortCommitHash(parentSHA)
	}
	key := "diff:commit:" + sha
	var target *diffTab
	for _, dt := range a.diffTabs {
		if dt.Key == key {
			target = dt
			break
		}
	}
	if target == nil {
		target = &diffTab{
			Key:           key,
			Kind:          diffTabCommit,
			Title:         a.tr("提交", "Commit") + " · " + shortSHA,
			CommitSHA:     sha,
			CommitShort:   shortSHA,
			ParentSHA:     parentSHA,
			ParentShort:   parentShort,
			CommitSubject: strings.TrimSpace(subject),
			ExpandedGaps:  make(map[string]bool),
			SelectedLines: make(map[string]map[int]bool),
			Loading:       true,
		}
		a.diffTabs = append(a.diffTabs, target)
	}
	a.activeDiffKey = target.Key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 1
	a.loadGitDiffIntoTab(target)
}

func (a *App) loadGitDiffIntoTab(dt *diffTab) {
	if dt == nil || a.gitRepo == nil {
		return
	}
	dt.loadSeq++
	seq := dt.loadSeq
	dt.Loading = true
	dt.Err = ""
	ignoreWS := a.cfg.DiffIgnoreWhitespace
	timeout := 10 * time.Second
	if dt.Kind == diffTabAllChanges || dt.Kind == diffTabStash || dt.Kind == diffTabCommit || dt.Kind == diffTabCompareRefs {
		timeout = 20 * time.Second
	}
	repo := a.gitRepo
	run := func() (*git.FileDiffResult, []git.FileDiffData, []git.BlameLine, string, string, string, bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		switch dt.Kind {
		case diffTabAllChanges:
			files, err := repo.AllChangesDiff(ctx, dt.Staged, ignoreWS)
			return nil, files, nil, "", "", "", false, err
		case diffTabStash:
			_, files, err := repo.StashDiff(ctx, dt.StashRef)
			return nil, files, nil, "", "", "", false, err
		case diffTabCompareRefs:
			files, err := repo.CompareRefsDiff(ctx, dt.CompareBase, dt.CompareTarget, ignoreWS)
			return nil, files, nil, "", "", "", false, err
		case diffTabCommitFile:
			parent := dt.ParentSHA
			if parent == "" {
				parent = repo.CommitParentSHA(ctx, dt.CommitSHA)
			}
			res, err := repo.CommitFileDiff(ctx, dt.CommitSHA, dt.RelPath, dt.OldPath, git.DiffOptions{
				IgnoreWhitespace: ignoreWS,
			})
			return res, nil, nil, parent, "", "", false, err
		case diffTabCommit:
			parent := dt.ParentSHA
			if parent == "" {
				parent = repo.CommitParentSHA(ctx, dt.CommitSHA)
			}
			files, err := repo.CommitDiff(ctx, dt.CommitSHA, ignoreWS)
			return nil, files, nil, parent, "", "", false, err
		default:
			res, err := repo.FileDiffWithOptions(ctx, dt.RelPath, dt.Staged, git.DiffOptions{
				IgnoreWhitespace: ignoreWS,
			})
			blames, _ := repo.BlameFile(ctx, dt.RelPath)
			var baseText, baseSrc string
			var hasBase bool
			if !dt.Staged && err == nil {
				if idxTxt, iErr := repo.ShowIndexFile(ctx, dt.RelPath); iErr == nil {
					baseText, baseSrc, hasBase = idxTxt, "index", true
				} else if headTxt, hErr := repo.ShowHEADFile(ctx, dt.RelPath); hErr == nil {
					baseText, baseSrc, hasBase = headTxt, "head", true
				} else {
					baseText, baseSrc, hasBase = "", "empty", true
				}
			}
			return res, nil, blames, "", baseText, baseSrc, hasBase, err
		}
	}
	applyResult := func(res *git.FileDiffResult, multi []git.FileDiffData, blames []git.BlameLine, parent, baseText, baseSrc string, hasBase bool, err error) {
		dt.Loading = false
		if err != nil {
			dt.Err = err.Error()
			return
		}
		if parent != "" && dt.ParentSHA == "" {
			dt.ParentSHA = parent
			dt.ParentShort = shortCommitHash(parent)
		}
		dt.Result = res
		dt.MultiFiles = multi
		if res != nil && dt.OldPath == "" && res.OldPath != "" {
			dt.OldPath = res.OldPath
		}
		if hasBase {
			a.syncEditableDiffTabBase(dt, baseText, baseSrc)
		}
		if res != nil && (a.win == nil || a.activeDiffKey == dt.Key) {
			a.gitDiffResult = res
		}
		if dt.RelPath != "" && len(blames) > 0 {
			a.gitBlameByFile[dt.RelPath] = blames
		}
	}
	if a.win == nil {
		res, multi, blames, parent, baseText, baseSrc, hasBase, err := run()
		applyResult(res, multi, blames, parent, baseText, baseSrc, hasBase, err)
		return
	}
	win := a.win
	go func() {
		res, multi, blames, parent, baseText, baseSrc, hasBase, err := run()
		win.Update(func() {
			if a.gitRepo != repo || dt.loadSeq != seq {
				return
			}
			applyResult(res, multi, blames, parent, baseText, baseSrc, hasBase, err)
			if err != nil {
				a.statusMsg = a.tr("Diff 加载失败: ", "Diff load failed: ") + err.Error()
			}
		})
	}()
}

func (a *App) focusedEditor(tab *editorTab) (*editorTab, *editor.State) {
	if a.splitOpen && a.splitEditor != nil && a.splitEditor.Focused() {
		if stTab, ok := a.tabs[a.splitAbs]; ok && stTab != nil {
			return stTab, a.splitEditor
		}
		return tab, a.splitEditor
	}
	if tab != nil && tab.editor != nil && tab.editor.Focused() {
		return tab, tab.editor
	}
	return nil, nil
}

func (a *App) hasBlockingModal() bool {
	tagOpen := false
	gitLogStateMu.Lock()
	if st := gitLogStates[a]; st != nil {
		tagOpen = st.tagOpen
	}
	gitLogStateMu.Unlock()
	return a.quickOpen || a.cmdPaletteOpen || a.symbolPickerOpen || a.renameOpen || a.gitRepoPickerOpen ||
		a.clearRecentsOpen || a.ai.renamingID != "" || a.ai.images.full != nil ||
		a.ai.terminalCommand != nil || a.ai.blockPreview != nil || a.ai.commands.dialog != nil || a.ai.commands.addDir != "" || a.toastDetail != nil ||
		a.quickFixOpen || a.projectPickerOpen || a.searchDialogOpen || a.usagesOpen || a.navChoicesOpen ||
		a.branchPickerOpen || a.newBranchOpen || a.branchRenameOpen || a.conflictsModalOpen || a.ideaMergeOpen ||
		a.hasGitAdvancedModalOpen() || tagOpen || a.inlineAI.open ||
		a.tabSwitcherOpen || a.settingsOpen || a.dirtyCloseOpen || a.gotoLineOpen ||
		a.smartStepOpen || a.breakpointsOpen || a.aiReviewOpen || a.ai.importOpen || a.wsSymbolsOpen || a.bookmarksOpen ||
		a.runConfigOpen || a.recentFilesOpen || a.peekDefOpen || a.treeDeleteConfirm || a.lspMsgReqOpen ||
		a.genModalOpen || a.procPickerOpen || a.remoteAttachOpen || a.dbgDumpOpen || a.hasBlockingPluginModal() || a.hasPRModalOpen() ||
		a.agents.newTaskModalOpen || a.agents.deleteModalOpen || a.aiDelegateModalOpen()
}

func (a *App) jumpLastEditLocation() {
	if a.lastEditLoc == nil {
		a.statusMsg = a.tr("暂无上次编辑位置记录", "No last edit location yet")
		return
	}
	loc := *a.lastEditLoc
	a.pushHistory()
	a.navigateTo(loc.absPath, loc.line, loc.col)
}

func (a *App) switchAdjacentTab(delta int) {
	if len(a.openOrder) <= 1 {
		return
	}
	idx := slices.Index(a.openOrder, a.activeAbs)
	if idx < 0 {
		idx = 0
	}
	next := (idx + delta + len(a.openOrder)) % len(a.openOrder)
	a.openFileTab(a.openOrder[next])
}

func (a *App) jumpToTestFile(tab *editorTab) {
	if tab == nil || tab.doc == nil {
		return
	}
	abs := tab.doc.AbsPath
	ext := filepath.Ext(abs)
	base := strings.TrimSuffix(filepath.Base(abs), ext)
	dir := filepath.Dir(abs)

	var candidates []string
	switch strings.ToLower(ext) {
	case ".go":
		if strings.HasSuffix(base, "_test") {
			candidates = append(candidates, filepath.Join(dir, strings.TrimSuffix(base, "_test")+".go"))
		} else {
			candidates = append(candidates, filepath.Join(dir, base+"_test.go"))
		}
	case ".java", ".kt":
		if strings.HasSuffix(base, "Test") {
			implName := strings.TrimSuffix(base, "Test") + ext
			candidates = append(candidates,
				filepath.Join(dir, implName),
				filepath.Join(strings.Replace(dir, string(filepath.Separator)+"test"+string(filepath.Separator), string(filepath.Separator)+"main"+string(filepath.Separator), 1), implName),
			)
		} else {
			testName := base + "Test" + ext
			candidates = append(candidates,
				filepath.Join(dir, testName),
				filepath.Join(strings.Replace(dir, string(filepath.Separator)+"main"+string(filepath.Separator), string(filepath.Separator)+"test"+string(filepath.Separator), 1), testName),
			)
		}
	case ".ts", ".tsx", ".js", ".jsx":
		if strings.HasSuffix(base, ".test") {
			candidates = append(candidates, filepath.Join(dir, strings.TrimSuffix(base, ".test")+ext))
		} else if strings.HasSuffix(base, ".spec") {
			candidates = append(candidates, filepath.Join(dir, strings.TrimSuffix(base, ".spec")+ext))
		} else {
			candidates = append(candidates,
				filepath.Join(dir, base+".test"+ext),
				filepath.Join(dir, base+".spec"+ext),
			)
		}
	case ".py":
		if strings.HasPrefix(base, "test_") {
			candidates = append(candidates, filepath.Join(dir, strings.TrimPrefix(base, "test_")+".py"))
		} else if strings.HasSuffix(base, "_test") {
			candidates = append(candidates, filepath.Join(dir, strings.TrimSuffix(base, "_test")+".py"))
		} else {
			candidates = append(candidates,
				filepath.Join(dir, "test_"+base+".py"),
				filepath.Join(dir, base+"_test.py"),
			)
		}
	}
	for _, cand := range candidates {
		if _, err := os.Stat(cand); err == nil {
			a.openFileTab(cand)
			a.statusMsg = a.tr("已切换到 ", "Switched to ") + filepath.Base(cand)
			return
		}
	}
	a.statusMsg = a.tr("未找到对应的测试 / 源码文件", "No matching test or source file found")
}

func (a *App) jumpMethod(tab *editorTab, dir int) {
	if tab == nil || tab.doc == nil {
		return
	}
	syms := a.ensureTabOutline(tab)
	if len(syms) == 0 {
		return
	}
	curLine := tab.editor.CursorPos().Line + 1
	targetLine := 0
	if dir > 0 {
		for _, s := range syms {
			if s.StartLine > curLine {
				targetLine = s.StartLine
				break
			}
		}
		if targetLine == 0 {
			targetLine = syms[0].StartLine
		}
	} else {
		for i := len(syms) - 1; i >= 0; i-- {
			if syms[i].StartLine < curLine {
				targetLine = syms[i].StartLine
				break
			}
		}
		if targetLine == 0 {
			targetLine = syms[len(syms)-1].StartLine
		}
	}
	if targetLine > 0 {
		a.pushHistory()
		tab.editor.GoTo(editor.Pos{Line: targetLine - 1, Col: 0})
	}
}

func (a *App) warnExternalReadOnly(doc *engine.Document) bool {
	if doc == nil {
		return false
	}
	if a.sourceLocked(doc.AbsPath) {
		a.statusMsg = a.tr("该文件由插件编辑器管理。请先切换到内置编辑器。", "This file is managed by a plugin editor. Switch to the built-in editor first.")
		a.notifyToast(a.tr("文件编辑器", "File editor"), a.statusMsg, "warning")
		return true
	}
	if !doc.ExternalReadOnly {
		return false
	}
	name := filepath.Base(doc.AbsPath)
	if name == "" || name == "." {
		name = doc.RelPath
	}
	title := a.tr("外部只读文件不可修改", "External Read-Only File")
	detail := fmt.Sprintf(a.tr("%s 属于外部依赖库（只读），无法编辑", "%s is an external library file (read-only) and cannot be modified"), name)
	a.statusMsg = detail
	a.notifyToast(title, detail, "warning")
	return true
}

func (a *App) toggleCaseSelection(ed *editor.State) {
	if ed == nil || ed.Buffer == nil {
		return
	}
	sel := ed.Selection()
	start, end := sel.Anchor, sel.Head
	if start > end {
		start, end = end, start
	}
	if start == end {
		ed.Run(editor.SelectLarger)
		sel = ed.Selection()
		start, end = sel.Anchor, sel.Head
		if start > end {
			start, end = end, start
		}
	}
	if start == end {
		return
	}
	text := ed.Buffer.Slice(start, end)
	if text == strings.ToUpper(text) && text != strings.ToLower(text) {
		ed.Run(editor.Lowercase)
	} else {
		ed.Run(editor.Uppercase)
	}
}

func (a *App) toggleHideAllToolWindows() {
	if !a.zenHidden && (a.showSidebar || a.showBottom || a.showGitLog) {
		a.zenPrevSidebar = a.showSidebar
		a.zenPrevBottom = a.showBottom
		a.zenPrevGitLog = a.showGitLog
		a.showSidebar = false
		a.showBottom = false
		a.showGitLog = false
		a.zenHidden = true
	} else if a.zenHidden {
		a.showSidebar = a.zenPrevSidebar
		a.showBottom = a.zenPrevBottom
		a.showGitLog = a.zenPrevGitLog
		a.zenHidden = false
	} else {
		a.showSidebar = true
	}
}

func (a *App) runDefaultProjectAction(tab *editorTab) {
	// Run exactly what the terminal header run picker (and its green ▶) shows as active,
	// including auto-detected project tasks — not the Run/Debug dialog's last highlight.
	if rc, ok := a.pickedRunConfig(); ok {
		a.runTaskInTerminal(rc)
		return
	}
	if tab != nil && tab.doc != nil && tab.doc.LanguageID == "go" {
		if isPackageMainFile(tab) {
			pkg := "."
			if dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(tab.doc.RelPath))); dir != "." && dir != "" {
				pkg = "./" + dir
			}
			a.runMainInTerminal(pkg)
			return
		}
		a.runTestsFiltered(a.currentPkgPattern(), "")
		return
	}
	if detected := config.DetectProjectRunConfigs(a.eng.RootDir()); len(detected) > 0 {
		a.runTaskInTerminal(detected[0])
		return
	}
	a.runMainInTerminal(".")
}

func (a *App) workspaceMainPackages() []string {
	if a.eng == nil {
		return nil
	}
	root := a.eng.RootDir()
	if a.discoveredMainsRoot != root {
		a.discoveredMains = a.eng.DiscoverMainPackages()
		a.discoveredMainsRoot = root
	}
	return a.discoveredMains
}

func (a *App) findMatchingRunConfig(pkg, mode string) *config.RunConfig {
	wantPkg := strings.TrimSpace(pkg)
	if wantPkg == "" {
		wantPkg = "."
	}
	for i := range a.runConfigs.Configs {
		rc := &a.runConfigs.Configs[i]
		rcPkg := strings.TrimSpace(rc.Package)
		if rcPkg == "" {
			rcPkg = "."
		}
		rcMode := rc.Mode
		if rcMode != "test" {
			rcMode = "debug"
		}
		if rcPkg == wantPkg && rcMode == mode {
			return rc
		}
	}
	return nil
}

func (a *App) debugDefaultProjectAction(tab *editorTab) {
	// Prefer the run picker's configuration (same as ⌃R / ▶) whenever Delve can debug it;
	// otherwise fall back to debugging the target implied by the open file.
	if rc, ok := a.pickedRunConfig(); ok && isDelveDebuggable(rc) {
		a.debugRunConfig(rc)
		return
	}
	if tab != nil && tab.doc != nil && tab.doc.LanguageID == "go" {
		if strings.HasSuffix(tab.doc.RelPath, "_test.go") {
			a.launchDebugCurrentPkg("test")
			return
		}
		if isPackageMainFile(tab) {
			pkg := "."
			if dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(tab.doc.RelPath))); dir != "." && dir != "" {
				pkg = "./" + dir
			}
			if rc := a.findMatchingRunConfig(pkg, "debug"); rc != nil {
				a.debugRunConfig(*rc)
				return
			}
			a.launchDebugPackage("debug", pkg)
			return
		}
	}
	if mains := a.workspaceMainPackages(); len(mains) > 0 {
		if rc := a.findMatchingRunConfig(mains[0], "debug"); rc != nil {
			a.debugRunConfig(*rc)
			return
		}
		a.launchDebugPackage("debug", mains[0])
		return
	}
	if tab != nil && tab.doc != nil && tab.doc.LanguageID == "go" {
		pkg := a.currentPkgPattern()
		if a.eng != nil && a.eng.PackageHasTests(pkg) {
			a.launchDebugPackage("test", pkg)
			return
		}
	}
	a.showBottom = true
	a.bottomTab = bottomDebug
	a.notifyToast(
		a.tr("请选择调试目标", "Select Debug Target"),
		a.tr("未检测到工作区主程序或当前包测试，请在调试面板选择目标或创建运行配置。", "No main package or test file found; pick a target or create a Run Configuration."),
		"warning",
	)
}

// handleShortcuts dynamically dispatches active user/IDEA/Winc/VSCode shortcuts.
func (a *App) handleShortcuts(c *ui.Context, tab *editorTab) *editorTab {
	triggered := func(id keymap.ActionID) bool {
		for _, b := range a.bindings {
			if b.ID == id {
				if mods, key, ok := keymap.ParseStroke(b.Stroke); ok && c.Shortcut(mods, key) {
					return true
				}
			}
		}
		return false
	}
	isIdea := a.cfg.KeymapPreset == "" || a.cfg.KeymapPreset == "idea"

	// Always allow ⌘P in addition to IDEA's ⇧⌘O for Quick Open ergonomics.
	if triggered(keymap.ActionSearchEverywhere) || c.Shortcut(ui.Cmd, ui.KeyP) {
		if a.quickOpen {
			a.quickOpen = false
		} else {
			a.openQuickOpen()
		}
	}
	// Open Folder (⌘O) & Open Folder in New Window (⇧⌘N)
	if c.Shortcut(ui.Cmd, ui.KeyO) {
		a.pickFolderAndSwitch()
	}
	if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyN) {
		a.pickFolderAndOpenNewWindow()
	}
	// Command Palette: ⇧⌘P (Winc/VSCode) or ⇧⌘A (GoLand/IDEA Find Action)
	if triggered(keymap.ActionCommandPalette) || c.Shortcut(ui.Cmd|ui.Shift, ui.KeyP) || c.Shortcut(ui.Cmd|ui.Shift, ui.KeyA) {
		if a.cmdPaletteOpen {
			a.cmdPaletteOpen = false
		} else {
			a.openCommandPalette()
		}
	}
	// Go-to-Symbol in File: ⌘F12 (GoLand File Structure)
	if triggered(keymap.ActionFileStructure) {
		if a.symbolPickerOpen {
			a.symbolPickerOpen = false
		} else {
			a.openSymbolPicker()
		}
	}
	// GoLand Recent Files (⌘E or ⇧⌘E, includes closed files)
	if c.Shortcut(ui.Cmd, ui.KeyE) || c.Shortcut(ui.Cmd|ui.Shift, ui.KeyE) {
		if a.recentFilesOpen {
			a.recentFilesOpen = false
		} else {
			a.recentFilesOpen = true
			a.recentFilesQuery = ""
			a.recentFilesIdx = 0
		}
	}
	// GoLand Quick Definition Peek (⌘Y or ⌥Space)
	if (triggered(keymap.ActionQuickDefinition) || c.Shortcut(ui.Alt, ui.KeySpace)) && tab != nil {
		if a.peekDefOpen {
			a.cancelPendingPeek()
		} else {
			a.openQuickDefinitionPeek(tab.doc, tab.editor.Cursor())
		}
	}
	// GoLand Workspace Symbols: ⌥⌘O
	if triggered(keymap.ActionGotoSymbol) {
		if a.wsSymbolsOpen {
			a.wsSymbolsOpen = false
		} else {
			a.openWorkspaceSymbols()
		}
	}
	// Bookmarks: toggle on current line / open Bookmarks picker via the keymap (F3 / ⌘F3 on
	// macOS; F11 / ⇧F11 or VS Code ⌃⌥K on Linux/Windows, where F3 is Find Next), plus IDEA's ⌘2
	// alias
	if triggered(keymap.ActionToggleBookmark) && tab != nil {
		a.toggleBookmark()
	}
	if triggered(keymap.ActionShowBookmarks) || (isIdea && c.Shortcut(ui.Cmd, ui.Key2)) {
		a.bookmarksOpen = !a.bookmarksOpen
	}
	// Navigation Back / Forward (IDEA: ⌥⌘← / ⌥⌘→ plus ⌘[ / ⌘] secondary aliases!)
	if triggered(keymap.ActionBack) || (isIdea && c.Shortcut(ui.Cmd, ui.KeyBracketLeft)) {
		a.goBack()
		tab = a.currentTab()
	}
	if triggered(keymap.ActionForward) || (isIdea && c.Shortcut(ui.Cmd, ui.KeyBracketRight)) {
		a.goForward()
		tab = a.currentTab()
	}
	if triggered(keymap.ActionLastEditLocation) {
		a.jumpLastEditLocation()
		tab = a.currentTab()
	}
	if triggered(keymap.ActionPrevTab) {
		a.switchAdjacentTab(-1)
		tab = a.currentTab()
	}
	if triggered(keymap.ActionNextTab) {
		a.switchAdjacentTab(1)
		tab = a.currentTab()
	}
	// In-File Find (⌘F) & Replace (IDEA: ⌘R, Winc/VSCode: ⌥⌘F)
	if triggered(keymap.ActionFind) {
		a.openFindBar(false)
	}
	if triggered(keymap.ActionReplace) || c.Shortcut(ui.Cmd|ui.Alt, ui.KeyF) {
		a.openFindBar(true)
	}
	if triggered(keymap.ActionShowSettings) {
		if a.settingsOpen {
			a.settingsOpen = false
			a.flushPendingToolchainApply()
		} else {
			a.openSettings(a.settingsPage)
		}
	}
	if triggered(keymap.ActionToggleSidebar) {
		a.showSidebar = !a.showSidebar
	}
	if triggered(keymap.ActionToggleAgents) {
		if a.showSidebar && a.plugins.activeSidebarKey == "" && a.sidebarTab == sidebarAgents {
			a.showSidebar = false
		} else {
			a.focusSidebar(sidebarAgents)
		}
	}
	if triggered(keymap.ActionToggleDebugWindow) {
		if a.showBottom && a.bottomTab == bottomDebug {
			a.showBottom = false
		} else {
			a.openBottomDock(bottomDebug)
		}
	}
	if triggered(keymap.ActionToggleProblems) {
		if a.showBottom && a.bottomTab == bottomProblems {
			a.showBottom = false
		} else {
			a.openBottomDock(bottomProblems)
		}
	}
	if triggered(keymap.ActionToggleOutline) {
		if a.showSidebar && a.plugins.activeSidebarKey == "" && a.sidebarTab == 0 && a.outlineOpen {
			a.outlineOpen = false
		} else {
			a.focusSidebar(sidebarFiles)
			a.outlineOpen = true
		}
	}
	if triggered(keymap.ActionToggleBottomPanel) || triggered(keymap.ActionToggleTerminal) {
		if a.showBottom && a.bottomTab == bottomTerminal {
			a.showBottom = false
		} else {
			a.openBottomDock(bottomTerminal)
		}
	}
	if triggered(keymap.ActionHideAllWindows) {
		a.toggleHideAllToolWindows()
	}
	if triggered(keymap.ActionTabSwitcher) && len(a.openOrder) > 1 {
		a.tabSwitcherOpen = !a.tabSwitcherOpen
		a.tabSwitchIdx = 1 % len(a.openOrder)
	}
	if triggered(keymap.ActionFindInPath) {
		a.openSearchDialog("")
	}
	if triggered(keymap.ActionReplaceInPath) || c.Shortcut(ui.Cmd|ui.Shift, ui.KeyR) {
		a.searchReplaceOpen = true
		a.openSearchDialog("")
	}
	if triggered(keymap.ActionGitLog) {
		a.toggleGitLogPanel()
	}
	if triggered(keymap.ActionCheckinProject) {
		a.focusSidebar(sidebarGit)
		a.refreshGit()
	}
	if triggered(keymap.ActionVcsPull) && a.gitStatus.IsRepo {
		a.triggerGitPull("", git.PullStrategyAuto)
	}
	if triggered(keymap.ActionVcsPush) && a.gitStatus.IsRepo {
		a.openGitPushDialog("")
	}
	// Global Undo / Redo (⌘Z / ⇧⌘Z):
	// 1. Non-editable Diff tab active -> Diff stage/revert Undo/Redo.
	// 2. When no code editor (HandleInput) is focused -> Workspace FS Undo/Redo
	//    (reverses/re-applies accidental folder/file drag moves, renames, creates, duplicates, and pastes).
	//    Note: We intentionally do NOT register window c.Shortcut(⌘Z/⇧⌘Z) while a code editor is
	//    focused because MyGo's rt.claimed(k) would intercept keys before editor.View's HandleInput;
	//    instead, st.OnInput handles editor-focused fallback seamlessly when !Buffer.CanUndo()/CanRedo().
	fileTab, _ := a.visibleFileEditor(c, tab)
	if fileTab == nil && !a.hasBlockingModal() {
		editorFocused := (tab != nil && tab.editor != nil && tab.editor.Focused()) ||
			(a.splitOpen && a.splitEditor != nil && a.splitEditor.Focused()) ||
			a.isDiffTabEditableActive(a.activeDiffTab())
		if (a.activeDiffKey != "" || a.page == 1) && !a.isDiffTabEditableActive(a.activeDiffTab()) {
			if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyZ) {
				a.redoDiffOpKey(a.activeDiffTab(), c.ShortcutRepeated())
			} else if c.Shortcut(ui.Cmd, ui.KeyZ) {
				a.undoDiffOpKey(a.activeDiffTab(), c.ShortcutRepeated())
			}
		} else if !editorFocused {
			if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyZ) && !c.ShortcutRepeated() {
				a.redoWorkspaceFS()
			} else if c.Shortcut(ui.Cmd, ui.KeyZ) && !c.ShortcutRepeated() {
				a.undoWorkspaceFS()
			}
		}
	}
	// Save All modified tabs (⇧⌘S) & Reopen Last Closed Tab (⌥⇧⌘T)
	if fileTab == nil && c.Shortcut(ui.Cmd|ui.Shift, ui.KeyS) {
		a.saveAllTabs()
		if a.eng != nil {
			a.invalidateLiveTargetsInDir(a.eng.RootDir())
		}
	}
	if c.Shortcut(ui.Alt|ui.Cmd|ui.Shift, ui.KeyT) {
		a.reopenLastClosedTab()
	}
	// Move active tab left / right (⇧⌘[ / ⇧⌘])
	virtualTabFocused := a.activeDiffKey == "" && (a.plugins.activeTabKey != "" || a.pr.activeTabKey != "" || a.agents.activeReviewKey != "")
	if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyBracketLeft) && !virtualTabFocused && tab != nil {
		a.moveTab(tab.doc.AbsPath, -1)
	}
	if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyBracketRight) && !virtualTabFocused && tab != nil {
		a.moveTab(tab.doc.AbsPath, 1)
	}
	// Split Editor toggle (⌘\) & Go to Line (⌘L)
	if c.Shortcut(ui.Cmd, ui.KeyBackslash) {
		a.toggleSplitPane()
	}
	// Built-in AI Agent Sidebar (⌘I), Send Selection to AI (⇧⌘L), & Inline AI Edit (⌥⌘K)
	if triggered(keymap.ActionToggleAI) {
		a.toggleAISidebar(c)
	}
	if triggered(keymap.ActionSendSelectionToAI) {
		a.sendSelectionToAI(c)
	}
	if triggered(keymap.ActionInlineAIEdit) {
		a.openInlineAIEdit(c)
	}
	if triggered(keymap.ActionDelegateAgent) {
		a.openAIDelegateModal("")
	}
	if triggered(keymap.ActionGotoLine) && !virtualTabFocused && tab != nil && fileTab == nil && tab.surface == nil {
		a.gotoLineOpen = true
		pos := tab.editor.CursorPos()
		a.gotoLineInput = fmt.Sprintf("%d", pos.Line+1)
	}
	if fileTab == nil && c.Shortcut(ui.Cmd, ui.KeyW) {
		if a.activeDiffKey != "" {
			a.closeDiffTab(a.activeDiffKey)
		} else if a.plugins.activeTabKey != "" {
			a.closePluginTab(a.plugins.activeTabKey)
		} else if a.pr.activeTabKey != "" {
			a.closePRTab(a.pr.activeTabKey)
		} else if a.agents.activeReviewKey != "" {
			a.closeAgentReviewTab(a.agents.activeReviewKey)
		} else if tab != nil {
			a.requestCloseTab(tab.doc.AbsPath)
			tab = a.currentTab()
		}
	}
	if fileTab == nil && c.Shortcut(ui.Cmd, ui.KeyS) {
		if dt := a.activeDiffTab(); a.isDiffTabEditableActive(dt) {
			a.saveEditableDiffTab(dt)
		} else if !virtualTabFocused && tab != nil {
			saveTab := tab
			if a.splitOpen && a.splitEditor != nil && a.splitEditor.Focused() {
				if stTab, ok := a.tabs[a.splitAbs]; ok && stTab != nil {
					saveTab = stTab
				}
			}
			if saveTab.surface != nil {
				a.saveFileEditor(saveTab, "", false)
			} else if a.cfg.FmtOnSave && a.win != nil {
				expectedOrigin := saveTab.doc.Origin()
				go a.formatAndSaveTabWithOrigin(saveTab, expectedOrigin)
			} else {
				expectedOrigin := saveTab.doc.Origin()
				if err := a.eng.SaveFileWithOrigin(context.Background(), saveTab.doc.AbsPath, expectedOrigin); err != nil {
					if errors.Is(err, engine.ErrDocumentOriginDrifted) || errors.Is(err, engine.ErrDocumentDetached) {
						msg := a.tr("项目根身份已变更，无法将旧缓冲直接保存到当前路径（未保存内容已隔离保留）", "Workspace root changed; refused to overwrite replacement project with stale buffer (unsaved edits preserved in quarantine).")
						a.statusMsg = msg
						a.notifyToast(a.tr("保存已拦截", "Save Blocked"), msg, "warning")
					} else {
						a.statusMsg = "保存失败: " + err.Error()
					}
				} else {
					if strings.EqualFold(filepath.Base(saveTab.doc.AbsPath), ".editorconfig") {
						a.editorConfigGen++
					}
					a.markManifestDirtyIfApplicable(saveTab.doc.AbsPath)
					a.invalidateLiveTargetsInDir(filepath.Dir(saveTab.doc.AbsPath))
					a.statusMsg = "已保存 " + saveTab.doc.RelPath
					a.requestFilesRefresh()
				}
			}
		}
	}
	if !virtualTabFocused && tab != nil && tab.surface == nil && fileTab == nil {
		if triggered(keymap.ActionReformatCode) || triggered(keymap.ActionOptimizeImports) {
			go a.formatTab(tab)
		}
		if triggered(keymap.ActionToggleDiff) {
			if a.activeDiffKey != "" {
				a.activeDiffKey = ""
				a.page = 0
			} else {
				a.withFileRepository(a.editingFile(), func(rel string) {
					if a.gitStatus.IsRepo {
						a.openDiffTab(rel, false)
					} else {
						a.page = 1 - a.page
					}
				})
			}
		}
		if triggered(keymap.ActionGotoDeclaration) {
			if doc, off := a.activeNavTarget(tab); doc != nil {
				a.smartJumpAnchored(doc, off, a.captureCaretAnchor(doc, off))
			}
		}
		if triggered(keymap.ActionGotoImplementation) {
			if doc, off := a.activeNavTarget(tab); doc != nil {
				a.jumpImplementationsAnchored(doc, off, a.captureCaretAnchor(doc, off))
			}
		}
		if triggered(keymap.ActionGotoTypeDeclaration) {
			if doc, off := a.activeNavTarget(tab); doc != nil {
				a.jumpTypeDefinition(doc, off)
			}
		}
		if triggered(keymap.ActionGotoTest) {
			a.jumpToTestFile(tab)
			tab = a.currentTab()
		}
		if triggered(keymap.ActionFindUsages) || c.Shortcut(ui.Alt|ui.Cmd, ui.KeyF7) {
			if doc, off := a.activeNavTarget(tab); doc != nil {
				a.findUsagesAnchored(doc, off, a.captureCaretAnchor(doc, off))
			}
		}
		if triggered(keymap.ActionCallHierarchy) {
			if doc, off := a.activeNavTarget(tab); doc != nil {
				a.openCallHierarchy(doc, off)
			}
		}
		// Type Hierarchy: ⌃H in IDEA/Winc, plus ⌃⌘H macOS secondary alias so it
		// remains reachable even when a TextInput/SearchField is focused (MyGo's
		// macOS TextInput Emacs bindings claim ⌃H as Backspace before shortcuts).
		if triggered(keymap.ActionTypeHierarchy) || (ui.Cmd != ui.Ctrl && (isIdea || a.cfg.KeymapPreset == "winc") && c.Shortcut(ui.Ctrl|ui.Cmd, ui.KeyH)) {
			if doc, off := a.activeNavTarget(tab); doc != nil {
				a.openTypeHierarchy(doc, off)
			}
		}
		if triggered(keymap.ActionRenameElement) {
			a.openRenameSymbol(tab.doc, tab.editor.Cursor())
		}
		if triggered(keymap.ActionGenerate) {
			a.openGenerateModal(tab)
		}
		if triggered(keymap.ActionShowIntentionActions) {
			sel := tab.editor.Selection()
			a.openQuickFixRange(tab.doc, sel.Anchor, sel.Head)
		}
		if triggered(keymap.ActionSelectInTree) {
			a.focusSidebar(sidebarFiles)
			a.revealFileInTree(filepath.ToSlash(tab.doc.RelPath))
		}
		if triggered(keymap.ActionPrevMethod) {
			a.jumpMethod(tab, -1)
		}
		if triggered(keymap.ActionNextMethod) {
			a.jumpMethod(tab, +1)
		}
		if triggered(keymap.ActionFindNext) {
			if a.findBarOpen && a.findQuery != "" {
				a.findMatchIdx++
			} else {
				tab.editor.Run(editor.FindNext)
			}
		}
		if triggered(keymap.ActionFindPrev) {
			if a.findBarOpen && a.findQuery != "" {
				a.findMatchIdx--
			} else {
				tab.editor.Run(editor.FindPrevious)
			}
		}
		// Native MyGo Code Folding (⌘- Fold, ⌘= Unfold; ⇧⌘-/⇧⌘= bound directly in st.Bindings)
		if c.Shortcut(ui.Cmd, ui.KeyMinus) {
			tab.editor.Fold(tab.editor.CursorPos().Line)
		}
		if c.Shortcut(ui.Cmd, ui.KeyEqual) {
			tab.editor.Unfold(tab.editor.CursorPos().Line)
		}
		// Focused-editor custom actions (pure editor.Command bindings live directly on st.Bindings
		// via buildEditorBindings so MyGo's Zed defaults never hijack IDEA/Winc/VS Code keys!)
		if !a.hasBlockingModal() {
			if ft, ed := a.focusedEditor(tab); ed != nil {
				if triggered(keymap.ActionExtendSelection) {
					a.extendASTSelection(ft, ed)
				}
				if triggered(keymap.ActionShrinkSelection) {
					a.shrinkASTSelection(ft, ed)
				}
				if triggered(keymap.ActionDuplicateLine) {
					if ft != nil && a.warnExternalReadOnly(ft.doc) {
						// Read-only external library document; do not mutate.
					} else {
						sel := ed.Selection()
						if sel.Anchor != sel.Head {
							ed.Run(editor.DuplicateSelection)
						} else {
							ed.Run(editor.DuplicateLinesDown)
						}
					}
				}
				if triggered(keymap.ActionToggleCase) {
					if ft != nil && a.warnExternalReadOnly(ft.doc) {
						// Read-only external library document; do not mutate.
					} else {
						a.toggleCaseSelection(ed)
					}
				}
			}
		}
		// Native MyGo Multi-Cursor (⌥⌘↑/↓ AddCursor; ⌃G / ⌃⌘G bound in st.Bindings)
		if c.Shortcut(ui.Alt|ui.Cmd, ui.KeyUp) {
			tab.editor.Run(editor.AddCursorAbove)
		}
		if c.Shortcut(ui.Alt|ui.Cmd, ui.KeyDown) {
			tab.editor.Run(editor.AddCursorBelow)
		}
		if triggered(keymap.ActionToggleBreakpoint) {
			pos := tab.editor.CursorPos()
			_, _ = a.eng.ToggleBreakpoint(context.Background(), tab.doc.AbsPath, pos.Line+1, "", "user")
		}
		// Next / Previous Error (IDEA: F2 / ⇧F2; VSCode: F8 / ⇧F8)
		if !a.renameOpen && triggered(keymap.ActionNextError) {
			a.jumpDiagnostic(tab, +1)
		}
		if triggered(keymap.ActionPrevError) {
			a.jumpDiagnostic(tab, -1)
		}
	}
	if triggered(keymap.ActionViewBreakpoints) {
		a.openBreakpointsModal()
	}
	if triggered(keymap.ActionRunProject) {
		a.runDefaultProjectAction(tab)
	}
	if triggered(keymap.ActionDebugProject) {
		a.debugDefaultProjectAction(tab)
	}
	if triggered(keymap.ActionResume) {
		a.controlDebug("continue")
	}
	if triggered(keymap.ActionStepOver) {
		a.controlDebug("step_over")
	}
	if triggered(keymap.ActionStepInto) {
		a.controlDebug("step_in")
	}
	if triggered(keymap.ActionSmartStepInto) {
		a.triggerSmartStepInto()
	}
	if triggered(keymap.ActionStepOut) {
		a.controlDebug("step_out")
	}
	if triggered(keymap.ActionStopDebug) {
		a.controlDebug("stop")
	}
	if a.gutterRunMenuOpen && c.Shortcut(0, ui.KeyEscape) {
		a.gutterRunMenuOpen = false
	} else if a.navChoicesOpen && c.Shortcut(0, ui.KeyEscape) {
		a.closeNavChoices()
	} else if (a.peekDefOpen || a.peekDefCancel != nil) && c.Shortcut(0, ui.KeyEscape) {
		a.cancelPendingPeek()
	} else if a.hasPRModalOpen() && c.Shortcut(0, ui.KeyEscape) {
		a.closeAllPRModals()
	} else if a.navCancel != nil && !a.findBarOpen && (tab == nil || (!tab.compOpen && !a.hasActiveFIMGhost(tab))) && c.Shortcut(0, ui.KeyEscape) {
		a.cancelPendingNav()
	}
	return tab
}

func (a *App) jumpDiagnostic(tab *editorTab, dir int) {
	if tab == nil || tab.doc == nil {
		return
	}
	diags := a.eng.EditorDiagnostics(tab.doc)
	if len(diags) == 0 {
		a.statusMsg = "当前文件无编译错误或警告"
		return
	}
	curOff := tab.editor.Cursor()
	targetIdx := -1
	if dir >= 0 {
		for i, d := range diags {
			if d.Start > curOff {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			targetIdx = 0
		}
	} else {
		for i := len(diags) - 1; i >= 0; i-- {
			if diags[i].Start < curOff {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			targetIdx = len(diags) - 1
		}
	}
	d := diags[targetIdx]
	pos := tab.doc.Buffer.Pos(d.Start)
	tab.editor.GoTo(pos)
	msg := strings.TrimSpace(strings.SplitN(d.Message, "\n", 2)[0])
	a.statusMsg = fmt.Sprintf("[%d/%d] L%d: %s", targetIdx+1, len(diags), pos.Line+1, msg)
}

func (a *App) jumpTypeDefinition(doc *engine.Document, offset int) {
	if doc == nil || a.eng == nil {
		return
	}
	eng := a.eng
	ctx, cancel, seq := a.beginNavRequest(doc, "查找类型定义", "type definition")
	go func() {
		defer cancel()
		locs, err := eng.TypeDefinitionAtOffset(ctx, doc, offset)
		a.postUI(func() {
			if a.eng != eng || seq != a.navSeq {
				return
			}
			a.navCancel = nil
			a.clearPendingNavState()
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := a.formatNavError(doc, err)
				line := doc.Buffer.Pos(max(0, min(offset, doc.Buffer.Len()))).Line + 1
				a.eng.LogAt("error", "Navigation", a.tr("跳转类型定义失败", "Type Definition Failed"), err.Error(), doc.AbsPath, line)
				a.statusMsg = "Type definition: " + msg
				a.notifyToastSilentLog(a.tr("跳转类型定义失败", "Type Definition Failed"), msg, "warning")
				return
			}
			if len(locs) == 0 {
				a.statusMsg = "未找到该符号的类型定义"
				a.notifyToast(a.tr("未找到该符号的类型定义", "No Type Definition Found"), filepath.Base(doc.RelPath), "info")
				return
			}
			a.pushHistory()
			a.navigateTo(locs[0].Path, locs[0].Line, locs[0].Col)
			a.statusMsg = fmt.Sprintf("跳转到类型定义 %s:%d", locs[0].RelPath, locs[0].Line)
		})
	}()
}

func (a *App) copyTextFallback(text string) {
	a.pendingClipboard = text
	a.statusMsg = "已复制 " + text
}

func (a *App) handleDroppedFiles(paths []string) {
	if len(paths) == 0 {
		return
	}
	var openedFiles int
	var attachedImages int
	for _, raw := range paths {
		p := filepath.Clean(raw)
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if info.IsDir() {
			if len(paths) == 1 {
				a.switchWorkspace(p)
				a.notifyToast(a.tr("已切换工作区", "Workspace Switched"), filepath.Base(p), "success")
				return
			}
			a.openWorkspaceInNewWindow(p)
			continue
		}
		if a.ai.show && ai.IsSupportedImagePath(p) {
			if a.attachAIImageFile(p) {
				attachedImages++
				continue
			}
		}
		a.openFileTab(p)
		openedFiles++
	}
	if attachedImages > 0 {
		a.notifyToast(
			a.tr("已附加图片到 AI 对话", "Attached Images to AI Chat"),
			fmt.Sprintf(a.tr("已附加 %d 张图片", "Attached %d image(s)"), attachedImages),
			"info",
		)
	}
	if openedFiles > 0 {
		a.notifyToast(
			a.tr("已打开文件", "Opened Files"),
			fmt.Sprintf(a.tr("已打开 %d 个文件", "Opened %d file(s)"), openedFiles),
			"info",
		)
	}
}

func (a *App) triggerInstallCLI() {
	if a.onInstallCLI == nil {
		a.notifyToast(a.tr("命令行工具", "CLI Tool"), a.tr("请使用终端运行 gode --install-cli", "Run gode --install-cli from terminal"), "info")
		return
	}
	target, err := a.onInstallCLI()
	if err != nil {
		a.statusMsg = a.tr("安装 CLI 失败: ", "Install CLI failed: ") + err.Error()
		a.notifyToast(a.tr("安装 'gode' 命令行工具失败", "Failed to install 'gode' CLI"), err.Error(), "error")
		return
	}
	a.statusMsg = a.tr("已安装命令行工具: ", "Installed CLI: ") + target
	a.notifyToast(a.tr("已安装 'gode' 命令行工具", "Installed 'gode' CLI"), target, "success")
}

func (a *App) openCompareDiffTab(leftPath, rightPath string) {
	leftBytes, err1 := os.ReadFile(leftPath)
	rightBytes, err2 := os.ReadFile(rightPath)
	if err1 != nil || err2 != nil {
		return
	}
	leftRaw := strings.Split(strings.TrimSuffix(string(leftBytes), "\n"), "\n")
	rightRaw := strings.Split(strings.TrimSuffix(string(rightBytes), "\n"), "\n")
	leftLines := make([]git.DiffLine, len(leftRaw))
	for i, s := range leftRaw {
		leftLines[i] = git.DiffLine{Num: i + 1, Text: s}
	}
	rightLines := make([]git.DiffLine, len(rightRaw))
	for i, s := range rightRaw {
		rightLines[i] = git.DiffLine{Num: i + 1, Text: s}
	}
	hunk := git.DiffHunk{
		OldStart:   1,
		OldCount:   len(leftLines),
		NewStart:   1,
		NewCount:   len(rightLines),
		LeftLines:  leftLines,
		RightLines: rightLines,
		Kind:       "mod",
	}
	res := &git.FileDiffResult{
		RelPath: filepath.Base(rightPath),
		OldPath: filepath.Base(leftPath),
		Added:   len(rightLines),
		Deleted: len(leftLines),
		Hunks:   []git.DiffHunk{hunk},
	}
	key := "diff:compare:" + leftPath + ":" + rightPath
	dt := &diffTab{
		Key:           key,
		Kind:          diffTabCompare,
		Title:         filepath.Base(leftPath) + " ↔ " + filepath.Base(rightPath),
		RelPath:       rightPath,
		Result:        res,
		ExpandedGaps:  make(map[string]bool),
		SelectedLines: make(map[string]map[int]bool),
	}
	a.diffTabs = append(a.diffTabs, dt)
	a.activeDiffKey = key
	a.plugins.activeTabKey = ""
	a.pr.activeTabKey = ""
	a.page = 1
}

func (a *App) view(c *ui.Context) {
	defer a.finishGridFrame()
	if a.pendingClipboard != "" {
		c.WriteClipboard(a.pendingClipboard)
		a.pendingClipboard = ""
	}
	if len(a.pendingToasts) > 0 {
		for _, t := range a.pendingToasts {
			c.AddToast(t)
		}
		a.pendingToasts = a.pendingToasts[:0]
	}
	p := a.activePalette(c)
	if m := a.plugins.mgr; m != nil {
		if a.plugins.lastDark != p.Dark {
			a.plugins.lastDark = p.Dark
			m.NotifyTheme(p.Dark)
		}
		if a.plugins.lastLocale != a.cfg.Locale {
			a.plugins.lastLocale = a.cfg.Locale
			m.NotifyLocale(a.cfg.Locale)
		}
	}
	c.SetTheme(p.BuildUITheme())
	c.SetMenuPresentation(ui.PopoverMenus)

	tab := a.currentTab()
	if !a.hasBlockingModal() {
		tab = a.handleShortcuts(c, tab)
	} else {
		// When a modal is open, suppress global background shortcuts (⌘W, ⌘S, ⌘O, etc.)
		// so they never mutate the hidden editor underneath; only allow toggle-closing
		// the currently active launcher modal with its own shortcut.
		if a.quickOpen && c.Shortcut(ui.Cmd, ui.KeyP) {
			a.quickOpen = false
		} else if a.cmdPaletteOpen && (c.Shortcut(ui.Cmd|ui.Shift, ui.KeyP) || c.Shortcut(ui.Cmd|ui.Shift, ui.KeyA)) {
			a.cmdPaletteOpen = false
		} else if a.recentFilesOpen && (c.Shortcut(ui.Cmd, ui.KeyE) || c.Shortcut(ui.Cmd|ui.Shift, ui.KeyE)) {
			a.recentFilesOpen = false
		} else if (a.peekDefOpen || a.peekDefCancel != nil) && !a.lspMsgReqOpen && (a.eng == nil || a.eng.PendingPermission() == nil) && c.Shortcut(0, ui.KeyEscape) {
			a.cancelPendingPeek()
		}
	}

	// Root window container on recessed Winc FrameBg with Finder Drag & Drop support
	root := ui.Box(c.Key("gode-root")).Bind(&a.rootHandle).Fill().Background(p.FrameBg)
	if !a.hasBlockingModal() {
		if px, py, ok := root.PointerPosition(); ok {
			a.lastPointerX = px
			a.lastPointerY = py
			a.hasLastPointer = true
		}
	}
	if dropped := root.DroppedFiles(); len(dropped) > 0 {
		a.handleDroppedFiles(dropped)
	}
	a.fileDragDropHover = root.FileDragOver()

	root.Children(func() {
		ui.Column(c).Fill().Children(func() {
			showGitLog := a.showGitLog && a.cfg.ModuleEnabled("git")
			winHidden := c.WindowHidden()

			// Compute vertical height budget so dual bottom panels (Tools + Git Log)
			// never crush the code editor below a comfortable readable height.
			winH := a.rootHandle.Bounds(c).H
			if winH <= 0 {
				_, winH = c.Size()
			}
			effGitLogH := a.gitLogHeight
			effBottomH := a.bottomHeight
			gitLogMaxSash := float32(620)
			bottomMaxSash := float32(560)
			if winH > 0 {
				editorMinH := max(float32(240), winH*0.35)
				sashBudget := float32(0)
				if showGitLog && !a.gitLogMax {
					sashBudget += 6
				}
				if a.showBottom && !a.panelMax && !a.cfg.PanelDockRight {
					sashBudget += 6
				}
				availPanelsH := max(float32(140), winH-theme.StatusBarHeight-(theme.TopBarHeight+theme.IslandMargin)-sashBudget-editorMinH)
				bothBottom := showGitLog && !a.gitLogMax && a.showBottom && !a.panelMax && !a.cfg.PanelDockRight
				if bothBottom {
					totalWant := effGitLogH + effBottomH
					if totalWant > availPanelsH && totalWant > 0 {
						scale := availPanelsH / totalWant
						effGitLogH = max(float32(150), effGitLogH*scale)
						effBottomH = max(float32(130), effBottomH*scale)
						if effGitLogH+effBottomH > availPanelsH {
							effBottomH = max(float32(110), availPanelsH-effGitLogH)
						}
					}
					gitLogMaxSash = min(gitLogMaxSash, max(float32(180), availPanelsH-130))
					bottomMaxSash = min(bottomMaxSash, max(float32(140), availPanelsH-150))
				} else {
					if showGitLog && !a.gitLogMax {
						gitLogMaxSash = min(gitLogMaxSash, max(float32(180), availPanelsH))
						if effGitLogH > gitLogMaxSash {
							effGitLogH = gitLogMaxSash
						}
					}
					if a.showBottom && !a.panelMax && !a.cfg.PanelDockRight {
						bottomMaxSash = min(bottomMaxSash, max(float32(140), availPanelsH))
						if effBottomH > bottomMaxSash {
							effBottomH = bottomMaxSash
						}
					}
				}
			}

			// Unified single-row top bar (Plan C): traffic lights + sidebar toggle +
			// workspace switcher + file tabs + window actions. Keeps all islands below
			// aligned flush at Y = TopBarHeight + IslandMargin (44px) with zero traffic
			// light collision in both expanded and collapsed sidebar states.
			tab = a.currentTab()
			a.unifiedTopBarView(c, p, tab)

			// Keep the rail alive while the log or editor columns resize.
			ui.Row(c.Key("workbench")).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Stretch).Children(func() {
				a.activityRail(c, p)
				ui.Column(c.Key("workbench-content")).Grow(1).MinWidth(0).MinHeight(0).Children(func() {
					if !(showGitLog && a.gitLogMax) {
						// Main Island Stage (Sidebar + Workspace/Editor/Terminal Island)
						ui.Row(c.Key("main-stage")).Grow(1).FillWidth().MinHeight(0).
							Padding(0, theme.IslandMargin, 0, theme.IslandMargin).Children(func() {
							a.workspaceStage(c, p, func() {
								sbTrans := theme.SidebarTransition()
								if a.draggingSidebar || winHidden {
									sbTrans = theme.NoTransition()
								}
								if a.showSidebar {
									ui.Box(c.Key("sidebar-island")).Width(a.sidebarWidth).Shrink(0).FillHeight().
										Transition(sbTrans).Children(func() {
										a.sidebarView(c, p)
									})
									a.draggingSidebar = wincVerticalSash(c, p, "sidebar-sash", &a.sidebarWidth,
										theme.SidebarMinW, theme.SidebarMaxW, theme.SidebarDefaultW, false)
								} else {
									a.draggingSidebar = false
								}
								// Grow(1) flex container intentionally omits width/position Transition so
								// it always takes exact flex geometry immediately (no overlap, no 60fps
								// editor relayout, and no stuck blank void on occluded/background windows).
								ui.Box(c.Key("workspace-col")).Grow(1).MinWidth(0).FillHeight().Children(func() {
									tab = a.currentTab()
									a.workspaceColumn(c, p, tab, effBottomH, bottomMaxSash, winHidden)
								})

							})

							// Right-docked Native AI Agent Island (v2)
							aiTrans := ui.ElementTransition{
								Duration: theme.DurSidebar,
								Ease:     ui.EaseOut,
								Width:    true,
								Enter:    &ui.Motion{XPercent: 100, Opacity: 0},
								Exit:     &ui.Motion{XPercent: 100, Opacity: 0},
							}
							if a.ai.dragging || winHidden {
								aiTrans = theme.NoTransition()
							}
							if a.ai.show {
								a.ai.dragging = wincVerticalSash(c, p, "ai-sidebar-sash", &a.ai.width,
									aiSidebarMinW, aiSidebarMaxW, aiSidebarDefaultW, true)
								ui.Box(c.Key("ai-sidebar-island")).Width(a.ai.width).Shrink(0).FillHeight().
									Transition(aiTrans).Children(func() {
									a.aiSidebarView(c, p)
								})
							} else {
								a.ai.dragging = false
							}
						})
					}

					// Independent Full-Width Bottom Git Log Island (coexists with Terminal Island!)
					if showGitLog {
						glTrans := theme.PanelTransition()
						if a.draggingGitLog || winHidden {
							glTrans = theme.NoTransition()
						}
						if !a.gitLogMax {
							a.draggingGitLog = wincHorizontalSash(c, p, "gitlog-sash", &a.gitLogHeight,
								180, gitLogMaxSash, 330, true)
						} else {
							a.draggingGitLog = false
						}
						glBox := ui.Box(c.Key("gitlog-island")).FillWidth().
							Padding(0, theme.IslandMargin, 0, theme.IslandMargin).
							Transition(glTrans)
						if a.gitLogMax {
							glBox.Grow(1).MinHeight(0)
						} else {
							glBox.Height(effGitLogH).Shrink(0)
						}
						glBox.Children(func() {
							a.gitLogIslandView(c, p)
						})
					} else {
						a.draggingGitLog = false
					}

				})
			})
			// Winc recessed 26px status bar
			a.statusBarView(c, p, tab)
		})

		// MyGo updates input bindings while the control tree is built.
		// A key can arrive in the same frame as the final text input.
		if t, pane := a.visibleFileEditor(c, tab); t != nil && !a.hasBlockingModal() {
			a.fileEditorShortcuts(c, t, pane)
		}

		// Finder file/folder drag-over frosted glass drop overlay
		if a.fileDragDropHover {
			ui.Box(c.Key("file-drop-overlay")).Absolute().Fill().Center().
				Material(glass.Blur{Radius: 10}).Background(p.Accent.Alpha(0.08)).Children(func() {
				ui.Column(c).Padding(24, 36).Gap(8).Center().Radius(theme.RadiusCard).
					Material(glass.Glass{Tint: p.PopupBg.Alpha(0.9), Clarity: 0.25}).
					BorderWidth(1.5).BorderColor(p.Accent).Shadow(0, 14, 38, 0, ui.RGBA(0, 0, 0, 0.28)).Children(func() {
					theme.DrawIcon(c, theme.IconFolder, 28, p.Accent)
					ui.Text(c, a.tr("松开以在 Gode 中打开文件或文件夹", "Drop files or folder to open in Gode")).
						FontSize(14).Bold().TextColor(p.Text)
					ui.Text(c, a.tr("单个文件夹将切换当前工作区；代码文件将直接打开标签页", "A single folder switches workspace; files open as tabs")).
						FontSize(11.5).TextColor(p.TextMuted)
				})
			})
		}

		// Liquid Glass Toast notifications (bottom-right above status bar)
		ui.ToastViewportBase(c, func(viewport ui.Element, toasts []ui.Toast) {
			viewport.Padding(12, 14, 34, 14).AlignItems(ui.End).Gap(8)
			for _, t := range toasts {
				tp := ui.ToastBase(c, t)
				accent := p.Accent
				switch t.Type {
				case "success":
					accent = p.GitAdd
				case "error":
					accent = p.Error
				case "warning":
					accent = p.Warning
				}
				clickableBody := t.Action == "" && t.OnAction != nil
				maxW := float32(340)
				if clickableBody || t.Action != "" {
					maxW = 380
				}
				tp.Root.Row().MaxWidth(maxW).Padding(9, 10, 9, 12).Gap(8).AlignItems(ui.Center).
					Radius(theme.RadiusBar).
					Material(glass.Glass{Tint: p.PopupBg.Alpha(0.92), Clarity: 0.3}).
					BorderWidth(1).BorderColor(p.Border).Shadow(0, 8, 22, 0, ui.RGBA(0, 0, 0, 0.22))
				tp.Root.Children(func() {
					if clickableBody {
						body := tp.ActionButton().Row().Grow(1).MinWidth(0).Gap(10).AlignItems(ui.Center).
							Cursor(ui.CursorPointer).
							Tooltip(a.tr("点击查看完整日志", "Click to view full log"))
						if body.Hovered() {
							tp.Root.BorderColor(accent.Alpha(0.55))
						}
						body.Children(func() {
							ui.Box(c).Width(3).MinHeight(22).AlignSelf(ui.Stretch).Radius(1.5).Background(accent).Shrink(0)
							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								if t.Title != "" {
									ui.Text(c, t.Title).FontSize(11.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
								}
								if t.Description != "" {
									ui.Text(c, t.Description).FontSize(10.5).TextColor(p.TextMuted).MaxLines(2).Ellipsis("…")
								}
							})
							chevCol := p.TextDim
							if body.Hovered() {
								chevCol = p.Text
							}
							theme.DrawIcon(c, theme.IconChevR, 10, chevCol)
						})
					} else {
						ui.Box(c).Width(3).MinHeight(22).AlignSelf(ui.Stretch).Radius(1.5).Background(accent).Shrink(0)
						message := ui.ButtonBase(c).Column().AlignItems(ui.Stretch).Grow(1).Shrink(1).MinWidth(0).Gap(1).
							Cursor(ui.CursorPointer).Tooltip(a.tr("查看完整通知", "View full notification"))
						message.Children(func() {
							if t.Title != "" {
								ui.Text(c, t.Title).FontSize(11.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
							}
							if t.Description != "" {
								ui.Text(c, t.Description).FontSize(10.5).TextColor(p.TextMuted).MaxLines(2).Ellipsis("…")
							}
						})
						if message.Clicked() {
							a.toastDetail = &t
							c.CloseToast(t.ID)
						}
						if t.Action != "" {
							ab := tp.ActionButton().Padding(3, 8).Radius(theme.RadiusRow).Background(p.CurrentFile).Cursor(ui.CursorPointer).Shrink(0)
							if ab.Hovered() {
								ab.Background(p.Hover)
							}
							ab.Children(func() {
								ui.Text(c, t.Action).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
							})
						}
					}
					cb := tp.CloseButton().Width(18).Height(18).Center().Radius(4).Cursor(ui.CursorPointer).Shrink(0).
						Label(a.tr("关闭通知", "Dismiss notification"))
					if cb.Hovered() {
						cb.Background(p.Hover)
					}
					cb.Children(func() {
						theme.DrawIcon(c, theme.IconClose, 9, p.TextDim)
					})
				})
			}
		})
	})

	if a.quickOpen {
		a.quickOpenModal(c, p)
	}
	if a.cmdPaletteOpen {
		a.commandPaletteModal(c, p)
	}
	if a.symbolPickerOpen {
		a.symbolPickerModal(c, p)
	}
	if a.renameOpen {
		a.renameModal(c, p)
	}
	if a.quickFixOpen {
		a.quickFixModal(c, p)
	}
	if a.projectPickerOpen {
		a.projectPickerModal(c, p)
	}
	if a.gitRepoPickerOpen {
		a.gitRepoPicker(c, p)
	}
	if a.clearRecentsOpen {
		a.clearRecentsDialog(c, p)
	}
	if a.searchDialogOpen {
		a.searchDialogModal(c, p)
	}
	if a.usagesOpen {
		a.usagesModal(c, p)
	}
	if a.navChoicesOpen {
		a.navChoicesModal(c, p)
	}
	if a.navPendingVisible && a.navCancel != nil {
		a.navPendingPillView(c, p)
	}
	if a.branchPickerOpen {
		a.branchPickerModal(c, p)
	}
	if a.newBranchOpen {
		a.newBranchModal(c, p)
	}
	if a.branchRenameOpen {
		a.branchRenameModal(c, p)
	}
	if a.conflictsModalOpen {
		a.conflictsDialogModal(c, p)
	}
	if a.ideaMergeOpen {
		a.ideaMergeModal(c, p)
	}
	a.renderAllGitAdvancedModals(c, p)
	a.renderPRModals(c, p)
	if a.tabSwitcherOpen {
		a.tabSwitcherModal(c, p)
	}
	if a.settingsOpen {
		a.settingsModal(c, p)
	}
	if a.plugins.pendingCopyText != "" {
		c.WriteClipboard(a.plugins.pendingCopyText)
		a.plugins.pendingCopyText = ""
	}
	if a.plugins.pendingOpenURL != "" {
		c.Services().OpenURL(a.plugins.pendingOpenURL)
		a.plugins.pendingOpenURL = ""
	}
	if a.plugins.wfModal.Open {
		a.pluginWorkflowModal(c, p)
	}
	if a.plugins.promptForm.Open {
		a.pluginPromptFormModal(c, p)
	}
	if a.plugins.permConfirm.Open {
		a.pluginPermConfirmModal(c, p)
	}
	if a.lspScopeOpen {
		a.lspScopeModal(c, p)
	}
	if a.dirtyCloseOpen {
		a.dirtyCloseModal(c, p)
	}
	if a.treeDeleteConfirm {
		a.treeDeleteConfirmModal(c, p)
	}
	if a.gotoLineOpen {
		a.gotoLineModal(c, p)
	}
	if a.smartStepOpen {
		a.smartStepModal(c, p)
	}
	if a.breakpointsOpen {
		a.breakpointsModal(c, p)
	}
	if a.debugVarModal.open {
		a.debugVarInspectorModal(c, p)
	}
	if a.genModalOpen {
		a.generateModal(c, p)
	}
	if a.procPickerOpen {
		a.processPickerModal(c, p)
	}
	if a.remoteAttachOpen {
		a.remoteAttachModal(c, p)
	}
	if a.dbgDumpOpen {
		a.goroutineDumpModal(c, p)
	}
	if a.agents.newTaskModalOpen {
		a.newAgentTaskModalView(c, p)
	}
	if a.agents.deleteModalOpen {
		a.deleteWorktreeModalView(c, p)
	}
	if a.aiDelegateModalOpen() {
		a.aiDelegateModalView(c, p)
	}
	if a.aiReviewOpen {
		a.aiReviewModal(c, p)
	}
	if a.ai.importOpen {
		a.aiImportHistoryModal(c, p)
	}
	if a.ai.renamingID != "" {
		a.aiRenameDialog(c, p)
	}
	if a.ai.images.full != nil {
		a.chatImageDialog(c, p)
	}
	if a.ai.commands.dialog != nil {
		a.chatCommandGrantDialog(c, p)
	}
	if a.ai.commands.addDir != "" {
		a.commandAddDialog(c, p)
	}
	if a.ai.terminalCommand != nil {
		a.chatTerminalDialog(c, p)
	}
	if a.ai.blockPreview != nil {
		a.chatBlockDialog(c, p)
	}
	if a.toastDetail != nil {
		a.toastDetailDialog(c, p)
	}
	if a.wsSymbolsOpen {
		a.workspaceSymbolsModal(c, p)
	}
	if a.bookmarksOpen {
		a.bookmarksModal(c, p)
	}
	if a.runConfigOpen {
		a.runConfigModal(c, p)
	}
	if a.recentFilesOpen {
		a.recentFilesModal(c, p)
	}
	if a.peekDefOpen {
		a.quickDefPeekModal(c, p)
	}
	if a.eng.PendingPermission() != nil {
		a.mcpPermissionModal(c, p)
	}
	if a.lspMsgReqOpen {
		a.lspMessageRequestModal(c, p)
	}
	if a.suppressAutoFocusAbs != "" && a.activeAbs != a.suppressAutoFocusAbs {
		a.suppressAutoFocusAbs = ""
	}
	if a.pendingFocusEditorAbs != "" && a.activeAbs != a.pendingFocusEditorAbs {
		a.pendingFocusEditorAbs = ""
	}
	a.invalidatePendingNavIfDocChanged()
}

func (a *App) workspaceColumn(c *ui.Context, p theme.Palette, tab *editorTab, effBottomH, bottomMaxSash float32, winHidden bool) {
	if a.cfg.PanelDockRight {
		trans := theme.SidebarTransition()
		if a.draggingRight || winHidden {
			trans = theme.NoTransition()
		}
		ui.Row(c.Key("ws-dock-right")).Fill().Children(func() {
			if !(a.showBottom && a.panelMax) {
				ui.Box(c.Key("editor-island")).Grow(1).MinWidth(0).FillHeight().Children(func() {
					a.editorIslandCard(c, p, tab)
				})
			}
			if a.showBottom {
				if !a.panelMax {
					a.draggingRight = wincVerticalSash(c, p, "right-panel-sash", &a.rightPanelW,
						280, 760, theme.PanelRightDockW, true)
				} else {
					a.draggingRight = false
				}
				panel := ui.Box(c.Key("panel-island")).FillHeight().Transition(trans)
				if a.panelMax {
					panel.Grow(1).MinWidth(0)
				} else {
					panel.Width(a.rightPanelW).Shrink(0)
				}
				panel.Children(func() {
					a.bottomDrawerView(c, p)
				})
			} else {
				a.draggingRight = false
			}
		})
		return
	}

	trans := theme.PanelTransition()
	if a.draggingBottom || winHidden {
		trans = theme.NoTransition()
	}
	ui.Column(c.Key("ws-dock-bottom")).Fill().Clip().Children(func() {
		if !(a.showBottom && a.panelMax) {
			ui.Box(c.Key("editor-island")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				a.editorIslandCard(c, p, tab)
			})
		}
		if a.showBottom {
			if !a.panelMax {
				a.draggingBottom = wincHorizontalSash(c, p, "bottom-panel-sash", &a.bottomHeight,
					140, bottomMaxSash, theme.PanelDefaultH, true)
			} else {
				a.draggingBottom = false
			}
			panel := ui.Box(c.Key("panel-island")).FillWidth().Transition(trans)
			if a.panelMax {
				panel.Grow(1).MinHeight(0)
			} else {
				panel.Height(effBottomH).Shrink(0)
			}
			panel.Children(func() {
				a.bottomDrawerView(c, p)
			})
		} else {
			a.draggingBottom = false
		}
	})
}

func (a *App) formatTab(tab *editorTab) {
	if tab == nil || tab.doc == nil {
		return
	}
	eng := a.activeEngine()
	if eng == nil {
		return
	}
	absPath := tab.doc.AbsPath
	ctx, cancel := context.WithTimeout(context.Background(), lspFormatTimeout)
	defer cancel()
	res, err := eng.FormatFile(ctx, absPath)
	a.postUI(func() {
		if a.eng != eng {
			return
		}
		if err != nil {
			a.statusMsg = "格式化失败: " + err.Error()
			a.notifyToast(a.tr("格式化失败", "Format Failed"), err.Error(), "warning")
		} else if res != nil && res.Formatter != "" && res.Formatter != "none" {
			a.statusMsg = fmt.Sprintf("已使用 %s 格式化 %s", res.Formatter, tab.doc.RelPath)
		} else {
			a.statusMsg = "已整理导入并格式化 " + tab.doc.RelPath
		}
	})
}

func (a *App) formatAndSaveTab(tab *editorTab) {
	if tab == nil || tab.doc == nil {
		return
	}
	a.formatAndSaveTabWithOrigin(tab, tab.doc.Origin())
}

func (a *App) formatAndSaveTabWithOrigin(tab *editorTab, expectedOrigin engine.DocumentOrigin) {
	if tab == nil || tab.doc == nil {
		return
	}
	eng := a.activeEngine()
	if eng == nil {
		return
	}
	absPath := tab.doc.AbsPath
	ctx, cancel := context.WithTimeout(context.Background(), lspFormatTimeout)
	defer cancel()

	var (
		res    *engine.EditResult
		fmtErr error
	)
	if !tab.doc.IsDetached() {
		if curOrig, ok := eng.DocumentOriginForPath(absPath); ok && (expectedOrigin.OpenGeneration == 0 || curOrig.OpenGeneration == expectedOrigin.OpenGeneration) {
			res, fmtErr = eng.FormatFile(ctx, absPath)
		}
	}
	saveErr := eng.SaveFileWithOrigin(ctx, absPath, expectedOrigin)
	a.postUI(func() {
		if a.eng != eng {
			return
		}
		if saveErr != nil {
			if errors.Is(saveErr, engine.ErrDocumentOriginDrifted) || errors.Is(saveErr, engine.ErrDocumentDetached) {
				msg := a.tr("项目根身份已变更，无法将旧缓冲直接保存到当前路径（未保存内容已隔离保留）", "Workspace root changed; refused to overwrite replacement project with stale buffer (unsaved edits preserved in quarantine).")
				a.statusMsg = msg
				a.notifyToast(a.tr("保存已拦截", "Save Blocked"), msg, "warning")
				return
			}
			a.statusMsg = "保存失败: " + saveErr.Error()
			a.notifyToast(a.tr("保存失败", "Save Failed"), saveErr.Error(), "error")
			return
		}
		if strings.EqualFold(filepath.Base(absPath), ".editorconfig") {
			a.editorConfigGen++
		}
		a.markManifestDirtyIfApplicable(absPath)
		a.invalidateLiveTargetsInDir(filepath.Dir(absPath))
		a.requestFilesRefresh()
		a.refreshGit()
		if fmtErr == nil {
			if res != nil && res.Formatter != "" && res.Formatter != "none" {
				a.statusMsg = fmt.Sprintf("已使用 %s 格式化并保存 %s", res.Formatter, tab.doc.RelPath)
			} else {
				a.statusMsg = "已整理导入并保存 " + tab.doc.RelPath
			}
		} else {
			a.statusMsg = "已保存 " + tab.doc.RelPath
			a.notifyToast(a.tr("已保存（格式化未完成）", "Saved (Formatter Warning)"), fmtErr.Error(), "warning")
		}
	})
}
