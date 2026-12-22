package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/gitidentity"
	"gode/internal/gogen"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

var (
	_ DebugAdvancedController = (*Engine)(nil)
	_ DebugM2Controller       = (*Engine)(nil)
)

// MaxLSPFileBytes is the file size threshold (2 MiB) above which documents are
// marked LargeFile and skipped from LSP DidOpen/DidChange synchronization so
// language servers never stall on huge files.
const MaxLSPFileBytes = 2 << 20

const binaryProbeBytes = 8 << 10

// IsLargeFile reports whether sizeBytes exceeds MaxLSPFileBytes.
func IsLargeFile(sizeBytes int64) bool {
	return sizeBytes > MaxLSPFileBytes
}

// IsBinaryBytes inspects up to the first 8 KiB of b and reports whether the
// payload looks like binary data (contains a NUL byte or excessive non-UTF8 /
// control bytes).
func IsBinaryBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	probe := b
	truncated := false
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
		truncated = true
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return true
	}

	var controlBytes, invalidUTF8 int
	for i := 0; i < len(probe); {
		r, size := utf8.DecodeRune(probe[i:])
		if r == utf8.RuneError && size == 1 {
			// Avoid misclassifying a valid multi-byte UTF-8 rune split at the 8 KiB probe cut.
			if truncated && len(probe)-i < utf8.UTFMax {
				break
			}
			invalidUTF8++
			i++
			continue
		}
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' && r != '\f' && r != '\v' && r != 0x1b {
			controlBytes++
		} else if r == 0x7f {
			controlBytes++
		}
		i += size
	}

	n := len(probe)
	if controlBytes*10 > n {
		return true
	}
	if (controlBytes+invalidUTF8)*10 > n*3 {
		return true
	}
	return false
}

// InspectFile probes size and binary classification for absPath without loading
// large files completely into memory.
func InspectFile(absPath string) (FileMeta, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return FileMeta{}, err
	}
	meta := FileMeta{
		SizeBytes: info.Size(),
		LargeFile: IsLargeFile(info.Size()),
	}
	if info.IsDir() || info.Size() == 0 {
		return meta, nil
	}
	f, err := os.Open(absPath)
	if err != nil {
		return meta, err
	}
	defer f.Close()
	buf := make([]byte, min(int64(binaryProbeBytes), info.Size()))
	n, rErr := io.ReadFull(f, buf)
	if rErr != nil && !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF) {
		return meta, rErr
	}
	meta.BinaryFile = IsBinaryBytes(buf[:n])
	return meta, nil
}

// DocumentOriginKind classifies the authoritative source boundary of a Document.
type DocumentOriginKind string

const (
	DocOriginWorkspace        DocumentOriginKind = "workspace"
	DocOriginExternalReadOnly DocumentOriginKind = "external_readonly"
	DocOriginZip              DocumentOriginKind = "zip"
	DocOriginPreview          DocumentOriginKind = "preview"
)

// DocumentOrigin captures the immutable physical root and load-generation
// binding established when a Document was loaded from disk.
type DocumentOrigin struct {
	Kind           DocumentOriginKind
	Root           RootIdentity
	AbsPath        string
	CanonicalPath  string
	OpenGeneration uint64
	HasRoot        bool

	// Optional lexical parent root when AbsPath is a symlink inside one
	// attached workspace root targeting a file in another attached root.
	linkRoot    RootIdentity
	hasLinkRoot bool
	// True when AbsPath was opened as a symlink inside a workspace root
	// pointing outside all workspace roots (read-only/non-writable).
	externalSymlinkTarget bool
}

var (
	// ErrDocumentOriginDrifted is returned when an open Document's physical
	// workspace root was moved, replaced, retargeted, or re-attached.
	ErrDocumentOriginDrifted = errors.New("document workspace root identity drifted")
	// ErrDocumentDetached is returned when an operation references a Document
	// that was detached after its workspace root changed.
	ErrDocumentDetached = errors.New("document detached after workspace root change")
)

// Document holds the live editor.Buffer (shared directly with MyGo's ui/editor)
// alongside its on-disk baseline buffer for DiffView and LSP sync tracking.
type Document struct {
	AbsPath          string
	RelPath          string
	URI              string
	VirtualURI       string
	LanguageID       string
	LargeFile        bool
	BinaryFile       bool
	ExternalReadOnly bool
	SizeBytes        int64

	Original *editor.Buffer // Baseline on-disk text for gutter diff & DiffView
	Buffer   *editor.Buffer // Live editable buffer shared by GUI and MCP

	agentDiff *agentDiff // last pending review, protected by Engine.mu

	metaMu          sync.RWMutex // FileMeta & disk stat metadata, independent of slow LSP callbacks.
	diskSize        int64
	diskModNano     int64
	diskSavedVer    uint64
	hasDiskSavedVer bool
	sourceStale     atomic.Bool // Source handoff could not safely reload a replacement.
	detached        atomic.Bool // True once quarantined/evicted after root drift.
	mu              sync.Mutex
	origin          DocumentOrigin
	openGen         uint64
	lspClient       *lsp.Client
	lspVersion      int
	lastSyncedVer   uint64
	lspOpenGen      uint64
}

// Origin returns an immutable snapshot of the Document's captured physical root
// and open-generation binding.
func (d *Document) Origin() DocumentOrigin {
	if d == nil {
		return DocumentOrigin{}
	}
	d.mu.Lock()
	orig := d.origin
	if orig.Kind == "" && d.VirtualURI != "" && deps.IsZipURI(d.VirtualURI) {
		orig = DocumentOrigin{
			Kind:           DocOriginZip,
			AbsPath:        d.AbsPath,
			CanonicalPath:  d.VirtualURI,
			OpenGeneration: d.openGen,
		}
	}
	d.mu.Unlock()
	return orig
}

// OpenGeneration returns the monotonic open generation assigned to d.
func (d *Document) OpenGeneration() uint64 {
	if d == nil {
		return 0
	}
	return d.Origin().OpenGeneration
}

// Dirty reports whether d currently has unsaved in-memory edits.
func (d *Document) Dirty() bool {
	return d != nil && d.Buffer != nil && d.Buffer.Modified()
}

// IsDetached reports whether d was evicted/quarantined because its workspace
// root changed or was replaced.
func (d *Document) IsDetached() bool {
	return d != nil && d.detached.Load()
}

// GetRelPath returns the document's workspace-relative path safely across goroutines.
func (d *Document) GetRelPath() string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	rel := d.RelPath
	d.mu.Unlock()
	return rel
}

// SetRelPath updates the document's workspace-relative path safely across goroutines.
func (d *Document) SetRelPath(rel string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.RelPath = rel
	d.mu.Unlock()
}

// IsLargeFile reports whether the document exceeds MaxLSPFileBytes safely across goroutines.
func (d *Document) IsLargeFile() bool {
	if d == nil {
		return false
	}
	return d.Meta().LargeFile
}

// GetSizeBytes returns the document's last known size in bytes safely across goroutines.
func (d *Document) GetSizeBytes() int64 {
	if d == nil {
		return 0
	}
	return d.Meta().SizeBytes
}

// SetFileMeta updates the document's SizeBytes and LargeFile metadata safely across goroutines.
func (d *Document) SetFileMeta(size int64, large bool) {
	if d == nil {
		return
	}
	d.metaMu.Lock()
	d.SizeBytes = size
	d.LargeFile = large
	d.metaMu.Unlock()
}

// Meta returns size and large/binary flags for doc safely across goroutines.
func (d *Document) Meta() FileMeta {
	if d == nil {
		return FileMeta{}
	}
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	return FileMeta{
		SizeBytes:  d.SizeBytes,
		LargeFile:  d.LargeFile,
		BinaryFile: d.BinaryFile,
	}
}

func (d *Document) setFileMeta(size int64, binary bool) {
	var savedVer uint64
	if d.Buffer != nil {
		savedVer = d.Buffer.Version()
	}
	d.setFileMetaWithSavedVer(size, binary, savedVer)
}

func (d *Document) setFileMetaWithSavedVer(size int64, binary bool, savedVer uint64) {
	var diskSize, diskModNano int64
	hasDisk := false
	if d.AbsPath != "" && d.VirtualURI == "" {
		if info, err := os.Stat(d.AbsPath); err == nil && !info.IsDir() && info.Size() == size {
			diskSize = info.Size()
			diskModNano = info.ModTime().UnixNano()
			hasDisk = true
		}
	}
	d.metaMu.Lock()
	d.SizeBytes = size
	d.LargeFile = IsLargeFile(size)
	d.BinaryFile = binary
	if hasDisk {
		d.diskSize = diskSize
		d.diskModNano = diskModNano
	} else {
		d.diskSize = 0
		d.diskModNano = 0
	}
	d.diskSavedVer = savedVer
	d.hasDiskSavedVer = !binary
	d.metaMu.Unlock()
}

func (d *Document) setDirtyFileMetaAfterSave(curSize, writtenSize int64, savedVer uint64) {
	var diskSize, diskModNano int64
	hasDisk := false
	if d.AbsPath != "" && d.VirtualURI == "" {
		if info, err := os.Stat(d.AbsPath); err == nil && !info.IsDir() && info.Size() == writtenSize {
			diskSize = info.Size()
			diskModNano = info.ModTime().UnixNano()
			hasDisk = true
		}
	}
	d.metaMu.Lock()
	d.SizeBytes = curSize
	d.LargeFile = IsLargeFile(curSize)
	d.BinaryFile = false
	if hasDisk {
		d.diskSize = diskSize
		d.diskModNano = diskModNano
	} else {
		d.diskSize = 0
		d.diskModNano = 0
	}
	d.diskSavedVer = savedVer
	d.hasDiskSavedVer = true
	d.metaMu.Unlock()
}

func (d *Document) setDiskMeta(size, modNano int64) {
	if d == nil {
		return
	}
	d.metaMu.Lock()
	d.diskSize = size
	d.diskModNano = modNano
	d.metaMu.Unlock()
}

func (d *Document) diskMeta() (size, modNano int64) {
	if d == nil {
		return 0, 0
	}
	d.metaMu.RLock()
	size = d.diskSize
	modNano = d.diskModNano
	d.metaMu.RUnlock()
	return size, modNano
}

func (d *Document) diskSyncMeta() (size, modNano int64, savedVer uint64, hasSavedVer bool) {
	if d == nil {
		return 0, 0, 0, false
	}
	d.metaMu.RLock()
	size = d.diskSize
	modNano = d.diskModNano
	savedVer = d.diskSavedVer
	hasSavedVer = d.hasDiskSavedVer
	d.metaMu.RUnlock()
	return size, modNano, savedVer, hasSavedVer
}

func (d *Document) hasLSPClient() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	has := d.lspClient != nil
	d.mu.Unlock()
	return has
}

func (d *Document) smallText() bool {
	m := d.Meta()
	return !m.LargeFile && !m.BinaryFile
}

type docSyncState int

const (
	lspSyncNormal docSyncState = iota
	lspSyncCleanLargeOnDisk
	lspSyncUnsyncedLarge
)

// LSPServerState summarizes one configured language server for statusbar & Settings UI.
type LSPServerState struct {
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Command     string   `json:"command"`
	Args        []string `json:"args,omitempty"`
	LanguageIDs []string `json:"language_ids"`
	Extensions  []string `json:"extensions,omitempty"`
	Installed   bool     `json:"installed"`
	Status      string   `json:"status"`
	Active      bool     `json:"active"`
}

type lspEntry struct {
	key       string // map key in e.lspEntries ("go" for primary root, "go\x00<rootDir>" for attached roots)
	serverKey string // canonical config key (e.g. "go", "typescript")
	rootDir   string // workspace root directory for this server instance
	buildTags string // optional Go build tags (e.g. "wireinject") for on-demand tagged gopls views
	cfg       lsp.ServerConfig
	client    *lsp.Client
	status    string
	starting  bool
	idleTimer *time.Timer
	// gen identifies the current client start; it is bumped whenever a client is
	// started, replaced or idle-reaped so callbacks from older clients are ignored.
	gen uint64
}

// Engine is the core IDE workspace engine. It can run embedded inside the MyGo
// GUI process (serving both GUI and bridged MCP clients) or standalone in
// headless `--mcp` mode.
type Engine struct {
	servicesMu   sync.Mutex
	shuttingDown bool
	stopServices []func()
	drainOnce    sync.Once
	closeOnce    sync.Once
	closeErr     error
	rootDir      string
	rootsMu      sync.RWMutex
	roots        []WorkspaceRoot
	mode         string // "gui" or "headless"

	mu            sync.RWMutex
	docs          map[string]*Document            // keyed by clean abs path
	detachedDocs  []*Document                     // quarantined dirty docs whose root drifted
	docOpenGen    atomic.Uint64                   // monotonic Document open generation counter
	fsMutMu       sync.Mutex                      // short-lived exclusive file mutation guard (outside Engine.mu/doc.mu/rootsMu)
	diags         map[string][]lsp.Diagnostic     // keyed by clean abs path
	compCache     map[string][]lsp.CompletionItem // keyed by clean abs path
	breakpoints   map[string]map[int]Breakpoint   // absPath -> 1-based line -> Breakpoint
	aiEdited      map[string]*agentReview         // absPath -> pending review and conversations
	aiBaselines   map[string]*FileSnapshot        // absPath -> pre-AI snapshot baseline for review/undo
	checkpoints   []*TurnCheckpoint               // chronological per-turn Pre-Turn Checkpoints
	restoring     map[string]bool                 // files reserved while restoring a checkpoint
	activeTurnID  string
	checkpointSeq uint64
	activeFile    string
	cursorLine    int // 1-based
	cursorCol     int // 1-based

	cpSaveMu      sync.Mutex // serializes disk writes; always acquired before cpStoreMu
	cpStoreMu     sync.Mutex
	cpStorePath   string
	cpStoreLimits CheckpointStoreLimits
	cpSaveTimer   *time.Timer
	cpDirty       bool
	cpStoreClosed bool

	lspMu                sync.RWMutex
	closed               bool
	lspConfigs           map[string]lsp.ServerConfig
	lspConfigOrd         []string
	lspLangToKey         map[string]string
	lspExtToLang         map[string]string
	lspEntries           map[string]*lspEntry
	lspPrimaryKey        string
	lspAutoStart         bool
	lspIdleTimeout       time.Duration
	lspTaggedIdleTimeout time.Duration
	lspHotSet            map[string]bool // nil = no hibernation (sync all e.docs); non-nil = active hot absPaths
	onLSPMessageReq      func(title string, msgType int, actions []string) (string, bool)
	onLSPShowDoc         func(uri string, external bool, sel *lsp.Range) bool

	logMu           sync.RWMutex
	logs            []LogEntry
	logSeq          uint64
	unreadLogErrors int

	dapMu           sync.RWMutex
	dapClient       *dap.Client
	dapLaunchSeq    uint64
	dapLaunchCancel context.CancelFunc
	// dapCloseDone and dapLaunchDone let a new DebugLaunch wait for any
	// in-flight Stop/Close or superseded launch teardown to finish releasing
	// the old process and its listening ports before starting Delve again.
	dapCloseDone     chan struct{}
	dapLaunchDone    chan struct{}
	lastDebug        dap.Snapshot
	breakpointsMuted bool
	exceptionFilters []string
	debugWatches     []string
	// dapBpMu serializes breakpoint pushes to Delve (see pushFileBreakpoints).
	dapBpMu sync.Mutex

	vendorMu            sync.Mutex
	vendorChecked       bool
	vendorGoModMtime    int64
	vendorModTxtMtime   int64
	vendorNeedsReadonly bool

	toolsMu            sync.RWMutex
	rootDirPin         *engineDirIdentityPin
	lastTests          *gotools.TestReport
	lastTestsPin       *engineDirIdentityPin
	lastProfile        *gotools.ProfileReport
	lastProfilePin     *engineDirIdentityPin
	profileHistory     []*gotools.ProfileReport
	profileHistoryPins []*engineDirIdentityPin
	benchHistory       []*gotools.BenchSnapshot
	benchHistoryPins   []*engineDirIdentityPin
	formatterCfg       FormatterConfig

	postfixMu    sync.Mutex
	postfixCache map[string]postfixCacheEntry

	goIfaceCacheMu    sync.Mutex
	goIfaceCache      map[string]goIfaceCacheEntry
	goIfaceCacheSeq   uint64
	goIfaceParseCount atomic.Int64

	editorCfgMu         sync.Mutex
	editorCfgCache      map[string]editorConfigCacheEntry
	editorCfgParseCount atomic.Int64

	ifaceGutter ifaceGutterCache
	goASTNav    goASTNavCache

	// Unexported test seams for navigation routing and grace-window race testing.
	// Zero values use production defaults.
	navRaceGrace   time.Duration
	navDefQueryFn  func(ctx context.Context, doc *Document, line, col int) ([]LocationInfo, error)
	navImplQueryFn func(ctx context.Context, doc *Document, line, col int) ([]LocationInfo, error)
	navASTFn       func(ctx context.Context, doc *Document, snap editor.Snapshot, docVer uint64, offset int, reason string) *SmartNavResult
	navLSPStatusFn func(doc *Document) (ready bool, progress string, hasClient bool)

	mcpMu             sync.Mutex
	guiAttached       bool
	mcpMode           string
	mcpSessionAllowed bool
	mcpAllowedTools   map[string]bool
	agentActiveTool   string
	mcpLogs           []MCPCallRecord
	pendingPerm       *pendingPermission
	permSeq           uint64
	permTimeout       time.Duration

	listenersMu       sync.RWMutex
	onChange          func()
	onNavigate        func(absPath string, line, col int)
	onWorkspaceChange func(WorkspaceChange)

	watchMu       sync.Mutex
	watchStop     chan struct{}
	watchInterval time.Duration

	depsMgr        *deps.Manager
	depsEnvMu      sync.RWMutex
	depsEnvFn      func(providerID string) map[string]string
	depsGoProvider *deps.GoProvider
}

// New creates a workspace Engine rooted at rootDir.
func New(rootDir string, mode string) (*Engine, error) {
	var absRoot string
	if containsEngineDotDot(rootDir) {
		rawAbs := makeAbsRawEnginePath(rootDir)
		if resolved, ok := canonicalizePathWithAncestors(rawAbs); ok && !isEmptyEnginePath(resolved) {
			absRoot = resolved
		} else {
			absRoot = rawAbs
		}
	} else {
		var err error
		absRoot, err = filepath.Abs(rootDir)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace root: %w", err)
		}
		absRoot = filepath.Clean(absRoot)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat workspace root: %w", err)
	}
	if !info.IsDir() {
		absRoot = filepath.Dir(absRoot)
		info, err = os.Stat(absRoot)
		if err != nil {
			return nil, err
		}
	}
	absRoot = filepath.Clean(absRoot)
	if mode == "" {
		mode = "headless"
	}
	resolvedRoot := absRoot
	if canonRoot, ok := canonicalizePathWithAncestors(absRoot); ok && !isEmptyEnginePath(canonRoot) {
		resolvedRoot = canonRoot
	}
	var rootPinPtr *engineDirIdentityPin
	if rp, pinErr := captureEngineDirIdentityPin(absRoot, resolvedRoot); pinErr == nil {
		rpCopy := rp
		rootPinPtr = &rpCopy
	}
	eng := &Engine{
		rootDir:              absRoot,
		rootDirPin:           rootPinPtr,
		roots:                []WorkspaceRoot{{Name: workspaceRootBaseName(absRoot), Dir: absRoot, identity: info}},
		mode:                 mode,
		docs:                 make(map[string]*Document),
		diags:                make(map[string][]lsp.Diagnostic),
		compCache:            make(map[string][]lsp.CompletionItem),
		postfixCache:         make(map[string]postfixCacheEntry),
		goIfaceCache:         make(map[string]goIfaceCacheEntry),
		editorCfgCache:       make(map[string]editorConfigCacheEntry),
		breakpoints:          make(map[string]map[int]Breakpoint),
		aiEdited:             make(map[string]*agentReview),
		aiBaselines:          make(map[string]*FileSnapshot),
		lspConfigs:           make(map[string]lsp.ServerConfig),
		lspLangToKey:         make(map[string]string),
		lspExtToLang:         make(map[string]string),
		lspEntries:           make(map[string]*lspEntry),
		lspPrimaryKey:        "go",
		lspIdleTimeout:       2 * time.Minute,
		lspTaggedIdleTimeout: 30 * time.Second,
		formatterCfg: FormatterConfig{
			Formatters:      map[string]string{},
			OrganizeImports: true,
		},
	}
	goProv := deps.NewGoProvider()
	goProv.EnvOverrides = func() map[string]string {
		return eng.depsEnvFor("go")
	}
	mavenProv := deps.NewMavenProvider()
	mavenProv.EnvOverrides = func() map[string]string {
		return eng.depsEnvFor("maven")
	}
	gradleProv := deps.NewGradleProvider()
	gradleProv.EnvOverrides = func() map[string]string {
		return eng.depsEnvFor("gradle")
	}
	nodeProv := deps.NewNodeProvider()
	nodeProv.EnvOverrides = func() map[string]string {
		return eng.depsEnvFor("node")
	}
	cargoProv := deps.NewCargoProvider()
	cargoProv.EnvOverrides = func() map[string]string {
		return eng.depsEnvFor("cargo")
	}
	pythonProv := deps.NewPythonProvider()
	pythonProv.EnvOverrides = func() map[string]string {
		return eng.depsEnvFor("python")
	}
	eng.depsGoProvider = goProv
	eng.depsMgr = deps.NewManager("",
		goProv,
		mavenProv,
		gradleProv,
		nodeProv,
		cargoProv,
		pythonProv,
	)
	eng.ConfigureLSPs(lsp.BuiltinServerConfigs(true))
	trackEditorEngine(eng)
	return eng, nil
}

// RootDir returns the absolute workspace root directory.
func (e *Engine) RootDir() string { return e.rootDir }

// SetHooks registers UI callbacks invoked when state changes or MCP requests navigation.
func (e *Engine) SetHooks(onChange func(), onNavigate func(absPath string, line, col int)) {
	e.listenersMu.Lock()
	e.onChange = onChange
	e.onNavigate = onNavigate
	e.listenersMu.Unlock()
}

// SetLSPMessageRequestHandler registers a callback invoked when any language server
// sends a server-initiated window/showMessageRequest request, updating all currently
// running LSP clients as well as future ones.
func (e *Engine) SetLSPMessageRequestHandler(fn func(title string, msgType int, actions []string) (string, bool)) {
	e.lspMu.Lock()
	e.onLSPMessageReq = fn
	for entryKey, ent := range e.lspEntries {
		if ent != nil && ent.client != nil {
			ent.client.SetMessageRequestHandler(e.wrapLSPMessageRequestHandler(entryKey, ent, ent.gen, fn))
		}
	}
	e.lspMu.Unlock()
}

// SetLSPShowDocumentHandler registers a callback invoked when any language server
// sends a server-initiated window/showDocument request, updating all currently
// running LSP clients as well as future ones.
func (e *Engine) SetLSPShowDocumentHandler(fn func(uri string, external bool, sel *lsp.Range) bool) {
	e.lspMu.Lock()
	e.onLSPShowDoc = fn
	for entryKey, ent := range e.lspEntries {
		if ent != nil && ent.client != nil {
			ent.client.SetShowDocumentHandler(e.wrapLSPShowDocumentHandler(entryKey, ent, ent.gen, fn))
		}
	}
	e.lspMu.Unlock()
}

func (e *Engine) wrapLSPMessageRequestHandler(entryKey string, ent *lspEntry, gen uint64, fn func(title string, msgType int, actions []string) (string, bool)) func(title string, msgType int, actions []string) (string, bool) {
	if fn == nil {
		return nil
	}
	return func(title string, msgType int, actions []string) (string, bool) {
		e.lspMu.RLock()
		active := e.lspEntries[entryKey] == ent && ent.gen == gen
		e.lspMu.RUnlock()
		if !active {
			return "", false
		}
		return fn(title, msgType, actions)
	}
}

func (e *Engine) wrapLSPShowDocumentHandler(entryKey string, ent *lspEntry, gen uint64, fn func(uri string, external bool, sel *lsp.Range) bool) func(uri string, external bool, sel *lsp.Range) bool {
	if fn == nil {
		return nil
	}
	return func(uri string, external bool, sel *lsp.Range) bool {
		e.lspMu.RLock()
		active := e.lspEntries[entryKey] == ent && ent.gen == gen
		e.lspMu.RUnlock()
		if !active {
			return false
		}
		return fn(uri, external, sel)
	}
}

func (e *Engine) notifyChange() {
	e.listenersMu.RLock()
	fn := e.onChange
	e.listenersMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (e *Engine) notifyNavigate(absPath string, line, col int) {
	e.listenersMu.RLock()
	fn := e.onNavigate
	e.listenersMu.RUnlock()
	if fn != nil {
		fn(absPath, line, col)
	}
}

// SetAutoStartLSP enables or disables lazy on-open LSP startup when a document
// of a configured language is opened.
func (e *Engine) SetAutoStartLSP(enabled bool) {
	e.lspMu.Lock()
	e.lspAutoStart = enabled
	e.lspMu.Unlock()
}

// ConfigureLSPs replaces the active multi-language LSP routing table (built-in
// Go / TypeScript / Python / Rust / Java + user custom servers). Running servers
// whose configuration was removed or changed are closed cleanly.
func (e *Engine) ConfigureLSPs(configs []lsp.ServerConfig) {
	var toClose []*lsp.Client

	e.lspMu.Lock()
	nextConfigs := make(map[string]lsp.ServerConfig, len(configs))
	nextOrd := make([]string, 0, len(configs))
	nextLangToKey := make(map[string]string, len(configs)*2)
	nextExtToLang := make(map[string]string, len(configs)*2)

	for _, cfg := range configs {
		key := cfg.CanonicalKey()
		if key == "" || strings.TrimSpace(cfg.Command) == "" {
			continue
		}
		if cfg.Name == "" {
			cfg.Name = filepath.Base(cfg.Command)
		}
		if cfg.LanguageID == "" {
			cfg.LanguageID = key
		}
		if _, dup := nextConfigs[key]; !dup {
			nextOrd = append(nextOrd, key)
		}
		nextConfigs[key] = cfg
		for _, lid := range cfg.AllLanguageIDs() {
			nextLangToKey[lid] = key
		}
		for _, ext := range cfg.Extensions {
			ext = strings.ToLower(strings.TrimSpace(ext))
			if ext == "" {
				continue
			}
			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}
			// Preserve built-in fine-grained language IDs (e.g. .tsx -> typescriptreact)
			// while allowing custom extensions (e.g. .zig -> zig, .proto -> proto).
			if detectBuiltinLanguageID("file"+ext) == "plaintext" {
				nextExtToLang[ext] = cfg.LanguageID
			}
		}
	}

	for entryKey, ent := range e.lspEntries {
		cfgKey := ent.serverKey
		if cfgKey == "" {
			cfgKey = entryKey
		}
		newCfg, ok := nextConfigs[cfgKey]
		if !ok || !sameServerConfig(ent.cfg, newCfg) {
			if ent.idleTimer != nil {
				ent.idleTimer.Stop()
				ent.idleTimer = nil
			}
			if ent.client != nil {
				toClose = append(toClose, ent.client)
			}
			delete(e.lspEntries, entryKey)
		}
	}
	e.lspConfigs = nextConfigs
	e.lspConfigOrd = nextOrd
	e.lspLangToKey = nextLangToKey
	e.lspExtToLang = nextExtToLang
	if e.lspPrimaryKey == "" || nextConfigs[e.lspPrimaryKey].Command == "" {
		if _, ok := nextConfigs["go"]; ok {
			e.lspPrimaryKey = "go"
		} else if len(nextOrd) > 0 {
			e.lspPrimaryKey = nextOrd[0]
		}
	}
	e.lspMu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
	e.notifyChange()
}

func sameServerConfig(a, b lsp.ServerConfig) bool {
	if a.Command != b.Command ||
		a.DisableAutoModReadonly != b.DisableAutoModReadonly ||
		a.LanguageID != b.LanguageID ||
		a.MemoryLimit != b.MemoryLimit ||
		a.LightweightTagView != b.LightweightTagView ||
		a.GoplsStaticcheck != b.GoplsStaticcheck ||
		a.GoplsCompositeLiteralTypes != b.GoplsCompositeLiteralTypes {
		return false
	}
	return slices.Equal(a.Args, b.Args) &&
		slices.Equal(a.ExtraExcludeDirs, b.ExtraExcludeDirs) &&
		slices.Equal(a.ScopedDirs, b.ScopedDirs) &&
		a.SameEnv(b)
}

func (e *Engine) lspEntryKey(rootDir, serverKey string) string {
	clean := filepath.Clean(rootDir)
	if clean == "" || clean == "." || sameDirPath(clean, e.rootDir) {
		return serverKey
	}
	return serverKey + "\x00" + clean
}

// StartLSP launches a specific language server for the primary workspace root
// and registers it in the multi-LSP router under cfg.CanonicalKey().
func (e *Engine) StartLSP(ctx context.Context, cfg lsp.ServerConfig) error {
	return e.StartLSPInRoot(ctx, cfg, e.rootDir)
}

// StartLSPInRoot launches a language server scoped to rootDir (supporting
// independent per-project LSP instances in multi-root workspaces).
func (e *Engine) StartLSPInRoot(ctx context.Context, cfg lsp.ServerConfig, rootDir string) error {
	return e.startLSPForEntry(ctx, cfg, rootDir, "")
}

func (e *Engine) lspEntryKeyWithTags(rootDir, serverKey, buildTags string) string {
	if buildTags != "" {
		serverKey = serverKey + "#tags=" + buildTags
	}
	return e.lspEntryKey(rootDir, serverKey)
}

func (e *Engine) docLSPBuildTags(doc *Document) string {
	if doc == nil || doc.LanguageID != "go" {
		return ""
	}
	tags := extractDocBuildTags(doc)
	if len(tags) == 0 {
		return ""
	}
	e.lspMu.RLock()
	cfg, hasCfg := e.lspConfigs["go"]
	e.lspMu.RUnlock()
	if hasCfg && buildTagsAlreadyConfigured(tags, cfg) {
		return ""
	}
	return strings.Join(tags, ",")
}

func (e *Engine) startLSPForEntry(ctx context.Context, cfg lsp.ServerConfig, rootDir, buildTags string) error {
	key := cfg.CanonicalKey()
	if key == "" {
		return errors.New("lsp server config missing language ID")
	}
	if cfg.Name == "" {
		cfg.Name = filepath.Base(cfg.Command)
	}
	if cfg.LanguageID == "" {
		cfg.LanguageID = key
	}
	if isEmptyEnginePath(rootDir) {
		rootDir = e.rootDir
	}
	rootDir = safeCleanEnginePath(rootDir)

	if buildTags != "" {
		cfg.LightweightTagView = true
		tagFlag := "-tags=" + buildTags
		if !slices.Contains(cfg.ExtraBuildFlags, tagFlag) {
			cfg.ExtraBuildFlags = append(slices.Clone(cfg.ExtraBuildFlags), tagFlag)
		}
		if !strings.Contains(cfg.Name, "-tags=") {
			cfg.Name = fmt.Sprintf("%s (%s)", cfg.Name, tagFlag)
		}
	}
	entryKey := e.lspEntryKeyWithTags(rootDir, key, buildTags)

	var prevClient *lsp.Client
	e.lspMu.Lock()
	if e.closed {
		e.lspMu.Unlock()
		return nil
	}
	if buildTags == "" {
		if _, exists := e.lspConfigs[key]; !exists {
			e.lspConfigOrd = append(e.lspConfigOrd, key)
		}
		e.lspConfigs[key] = cfg
		for _, lid := range cfg.AllLanguageIDs() {
			e.lspLangToKey[lid] = key
		}
		for _, ext := range cfg.Extensions {
			ext = strings.ToLower(strings.TrimSpace(ext))
			if ext != "" && detectBuiltinLanguageID("file"+ext) == "plaintext" {
				if !strings.HasPrefix(ext, ".") {
					ext = "." + ext
				}
				e.lspExtToLang[ext] = cfg.LanguageID
			}
		}
	}
	ent := e.lspEntries[entryKey]
	if ent == nil {
		ent = &lspEntry{key: entryKey, serverKey: key, rootDir: rootDir, buildTags: buildTags}
		e.lspEntries[entryKey] = ent
	}
	ent.serverKey = key
	ent.rootDir = rootDir
	ent.buildTags = buildTags
	if ent.idleTimer != nil {
		ent.idleTimer.Stop()
		ent.idleTimer = nil
	}
	prevClient = ent.client
	ent.client = nil
	ent.cfg = cfg
	ent.status = "starting"
	ent.starting = true
	ent.gen++
	gen := ent.gen
	if buildTags == "" && (e.lspPrimaryKey == "" || (key == "go" && sameDirPath(rootDir, e.rootDir))) {
		e.lspPrimaryKey = key
	}
	e.lspMu.Unlock()

	if prevClient != nil {
		_ = prevClient.Close()
	}
	e.notifyChange()

	client, err := lsp.Start(ctx, cfg, rootDir, e.wrapLSPDiagnosticsHandler(entryKey, ent, gen), e.lspClientStatusHandler(ent, gen))
	if err != nil {
		e.lspMu.Lock()
		if cur := e.lspEntries[entryKey]; cur == ent && cur.gen == gen {
			cur.starting = false
			cur.status = "unavailable: " + err.Error()
		}
		e.lspMu.Unlock()
		e.Log("error", "LSP · "+cfg.Name, "语言服务器启动失败", err.Error())
		e.notifyChange()
		return err
	}

	// Wire server-initiated workspace/applyEdit so LSP refactors take effect live!
	client.SetApplyEditContextHandler(func(ctx context.Context, edit lsp.WorkspaceEdit) error {
		e.lspMu.RLock()
		active := e.lspEntries[entryKey] == ent && ent.gen == gen
		e.lspMu.RUnlock()
		if !active {
			return context.Canceled
		}
		_, applyErr := e.ApplyWorkspaceEdit(ctx, &edit)
		if applyErr == nil {
			e.notifyChange()
		}
		return applyErr
	})
	client.SetProgressHandler(func(_ string) {
		e.lspMu.RLock()
		active := e.lspEntries[entryKey] == ent && ent.gen == gen
		e.lspMu.RUnlock()
		if active {
			e.notifyChange()
		}
	})
	client.SetLogHandler(func(level, message string) {
		e.lspMu.RLock()
		active := e.lspEntries[entryKey] == ent && ent.gen == gen
		e.lspMu.RUnlock()
		if active {
			title := cfg.Name
			if level == "error" {
				title = cfg.Name + " 错误"
			} else if level == "warn" {
				title = cfg.Name + " 警告"
			}
			e.Log(level, "LSP · "+cfg.Name, title, message)
		}
	})

	e.lspMu.Lock()
	if cur := e.lspEntries[entryKey]; cur == ent && cur.gen == gen {
		client.SetMessageRequestHandler(e.wrapLSPMessageRequestHandler(entryKey, ent, gen, e.onLSPMessageReq))
		client.SetShowDocumentHandler(e.wrapLSPShowDocumentHandler(entryKey, ent, gen, e.onLSPShowDoc))
		cur.client = client
		cur.status = client.ReadyStatus()
		cur.starting = false
	} else {
		// Entry was replaced, closed, or superseded by a newer start while starting.
		e.lspMu.Unlock()
		_ = client.Close()
		return nil
	}
	e.lspMu.Unlock()

	// Sync hot open documents belonging to this server's root, language(s), and build tags.
	// When GUI cold-tab hibernation (lspHotSet) is active, avoid sending didOpen for cold
	// background tabs so gopls doesn't pin dozens of inactive packages in RAM.
	e.lspMu.RLock()
	hotSet := e.lspHotSet
	e.lspMu.RUnlock()

	e.mu.RLock()
	docs := make([]*Document, 0, len(e.docs))
	for _, d := range e.docs {
		if d == nil || !d.smallText() || d.VirtualURI != "" {
			continue
		}
		if e.serverKeyForLang(d.LanguageID) == key &&
			sameDirPath(e.RootDirForPath(d.AbsPath), rootDir) &&
			e.docLSPBuildTags(d) == buildTags {
			if hotSet != nil && !hotSet[d.AbsPath] && (d.Buffer == nil || !d.Buffer.Modified()) {
				continue
			}
			docs = append(docs, d)
		}
	}
	e.mu.RUnlock()
	for _, d := range docs {
		if e.verifyLiveDocument(d) == nil {
			e.syncDocToLSP(d)
		}
	}
	e.notifyChange()
	return nil
}

func (e *Engine) closeLSPsForRoot(rootDir string) {
	e.lspMu.Lock()
	var toClose []*lsp.Client
	for k, ent := range e.lspEntries {
		if ent == nil {
			continue
		}
		entRoot := ent.rootDir
		if entRoot == "" {
			entRoot = e.rootDir
		}
		if sameDirPath(entRoot, rootDir) {
			if ent.idleTimer != nil {
				ent.idleTimer.Stop()
				ent.idleTimer = nil
			}
			if ent.client != nil {
				toClose = append(toClose, ent.client)
				ent.client = nil
			}
			ent.starting = false
			ent.gen++
			delete(e.lspEntries, k)
		}
	}
	e.lspMu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

// StartLSPByKey starts or restarts a configured LSP server by its canonical key
// (e.g. "go", "typescript", "python", "rust", "java", or a custom key).
func (e *Engine) StartLSPByKey(ctx context.Context, key string) error {
	key = strings.ToLower(strings.TrimSpace(key))
	e.lspMu.RLock()
	cfg, ok := e.lspConfigs[key]
	e.lspMu.RUnlock()
	if !ok {
		return fmt.Errorf("no LSP server configured for %q", key)
	}
	return e.StartLSP(ctx, cfg)
}

// StartWorkspaceLSPs inspects workspace root markers (go.mod, tsconfig.json,
// pyproject.toml, Cargo.toml, pom.xml, etc.) and launches matching configured
// LSP servers concurrently in the background.
func (e *Engine) StartWorkspaceLSPs(ctx context.Context) {
	e.lspMu.RLock()
	ordered := make([]lsp.ServerConfig, 0, len(e.lspConfigOrd))
	for _, key := range e.lspConfigOrd {
		if cfg, ok := e.lspConfigs[key]; ok {
			ordered = append(ordered, cfg)
		}
	}
	e.lspMu.RUnlock()

	var matched []lsp.ServerConfig
	for _, cfg := range ordered {
		if e.workspaceHasMarkers(cfg.RootMarkers) {
			matched = append(matched, cfg)
		}
	}
	// If no markers matched any configured language yet, still check Go as a fallback
	// when a .go file exists at top level, without failing non-Go repos.
	if len(matched) == 0 {
		for _, cfg := range ordered {
			if cfg.CanonicalKey() == "go" && e.workspaceHasExt(".go") {
				matched = append(matched, cfg)
				break
			}
		}
	}
	if len(matched) > 0 {
		e.lspMu.Lock()
		e.lspPrimaryKey = matched[0].CanonicalKey()
		e.lspMu.Unlock()
	}

	var wg sync.WaitGroup
	for _, cfg := range matched {
		if lsp.ResolveBinary(cfg.Command) == "" {
			e.setLSPStatusForKey(cfg.CanonicalKey(), "not installed ("+cfg.Command+")")
			continue
		}
		serverCfg := cfg
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.StartLSP(ctx, serverCfg)
		}()
	}
	wg.Wait()
}

func (e *Engine) workspaceHasMarkers(markers []string) bool {
	for _, m := range markers {
		if m == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(e.rootDir, m)); err == nil {
			return true
		}
	}
	return false
}

func (e *Engine) workspaceHasExt(ext string) bool {
	entries, err := os.ReadDir(e.rootDir)
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if !ent.IsDir() && strings.EqualFold(filepath.Ext(ent.Name()), ext) {
			return true
		}
	}
	return false
}

// EnsureLSPForDoc lazily starts the configured LSP server for doc's language
// and owning workspace root in the background when auto-start is enabled.
func (e *Engine) EnsureLSPForDoc(doc *Document) {
	if doc == nil || !doc.smallText() || doc.VirtualURI != "" || editorOwnsBytes(doc) {
		return
	}
	if e.verifyLiveDocument(doc) != nil {
		return
	}
	e.ensureLSPForLangInRootWithTags(doc.LanguageID, e.RootDirForPath(doc.AbsPath), e.docLSPBuildTags(doc))
}

func (e *Engine) ensureLSPForLang(langID string) {
	e.ensureLSPForLangInRootWithTags(langID, e.rootDir, "")
}

func (e *Engine) ensureLSPForLangInRoot(langID, rootDir string) {
	e.ensureLSPForLangInRootWithTags(langID, rootDir, "")
}

func (e *Engine) ensureLSPForLangInRootWithTags(langID, rootDir, buildTags string) {
	if isEmptyEnginePath(rootDir) {
		rootDir = e.rootDir
	}
	rootDir = safeCleanEnginePath(rootDir)
	e.lspMu.Lock()
	key := e.lspLangToKey[strings.ToLower(strings.TrimSpace(langID))]
	if key == "" {
		e.lspMu.Unlock()
		return
	}
	baseEnt := e.lspEntries[e.lspEntryKey(rootDir, key)]
	baseActive := baseEnt != nil && (baseEnt.client != nil || baseEnt.starting)
	if !e.lspAutoStart && !(buildTags != "" && baseActive) {
		e.lspMu.Unlock()
		return
	}
	cfg, ok := e.lspConfigs[key]
	if !ok || strings.TrimSpace(cfg.Command) == "" {
		e.lspMu.Unlock()
		return
	}
	entryKey := e.lspEntryKeyWithTags(rootDir, key, buildTags)
	ent := e.lspEntries[entryKey]
	if ent != nil && ent.idleTimer != nil {
		ent.idleTimer.Stop()
		ent.idleTimer = nil
	}
	if ent != nil && (ent.client != nil || ent.starting || (ent.status != "" && ent.status != "idle" && ent.status != "hibernated")) {
		e.lspMu.Unlock()
		return
	}
	if buildTags != "" {
		cfg.LightweightTagView = true
	}
	if ent == nil {
		ent = &lspEntry{key: entryKey, serverKey: key, rootDir: rootDir, buildTags: buildTags, cfg: cfg}
		e.lspEntries[entryKey] = ent
	}
	if buildTags == "" && e.lspPrimaryKey == "" {
		e.lspPrimaryKey = key
	}
	if lsp.ResolveBinary(cfg.Command) == "" {
		ent.status = "not installed (" + cfg.Command + ")"
		e.lspMu.Unlock()
		e.notifyChange()
		return
	}
	ent.starting = true
	ent.status = "starting"
	e.lspMu.Unlock()
	if buildTags != "" {
		e.Log("info", "LSP", "自动启用 Go 构建标签", fmt.Sprintf("检测到 //go:build %s，正在按需启动 %s (-tags=%s)", buildTags, cfg.Name, buildTags))
	}
	e.notifyChange()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = e.startLSPForEntry(ctx, cfg, rootDir, buildTags)
	}()
}

// Close shuts down all background language servers, file watcher, and debuggers.
func (e *Engine) Close() error {
	e.DrainBackgroundServices()
	e.closeOnce.Do(func() { e.closeErr = e.closeResources() })
	return e.closeErr
}

// DrainBackgroundServices lets graceful shutdown finish task cancellation and
// history persistence before its bounded wait for language-server teardown.
func (e *Engine) DrainBackgroundServices() {
	e.drainOnce.Do(func() {
		e.servicesMu.Lock()
		e.shuttingDown = true
		stop := e.stopServices
		e.stopServices = nil
		e.servicesMu.Unlock()
		for _, f := range stop {
			f()
		}
		e.closeCheckpointStore()
	})
}

// StartBackgroundService registers a service and its blocking stop function
// together, so even SIGTERM during startup drains it before the engine closes.
func (e *Engine) StartBackgroundService(start func() func()) bool {
	e.servicesMu.Lock()
	defer e.servicesMu.Unlock()
	if e.shuttingDown {
		return false
	}
	e.stopServices = append(e.stopServices, start())
	return true
}

func (e *Engine) closeResources() error {
	e.releaseEditorFiles(nil, "")
	e.StopWatcher()
	e.dapMu.Lock()
	dc := e.dapClient
	cancelLaunch := e.dapLaunchCancel
	e.dapClient = nil
	e.dapLaunchCancel = nil
	e.dapLaunchSeq++
	e.dapMu.Unlock()
	if cancelLaunch != nil {
		cancelLaunch()
	}
	if dc != nil {
		_ = dc.Close()
	}

	e.lspMu.Lock()
	e.closed = true
	clients := make([]*lsp.Client, 0, len(e.lspEntries))
	for _, ent := range e.lspEntries {
		if ent.idleTimer != nil {
			ent.idleTimer.Stop()
			ent.idleTimer = nil
		}
		if ent.client != nil {
			clients = append(clients, ent.client)
			ent.client = nil
		}
		ent.starting = false
	}
	e.lspEntries = make(map[string]*lspEntry)
	e.lspMu.Unlock()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (e *Engine) setLSPStatusForKey(key, status string) {
	e.lspMu.Lock()
	ent := e.lspEntries[key]
	if ent == nil {
		ent = &lspEntry{key: key, serverKey: key, rootDir: e.rootDir, cfg: e.lspConfigs[key]}
		e.lspEntries[key] = ent
	}
	ent.status = status
	if status == "disconnected" {
		ent.client = nil
		ent.starting = false
	}
	e.lspMu.Unlock()
	e.notifyChange()
}

// lspClientStatusHandler returns the status callback for the client started as
// generation gen of ent. Callbacks from a client that was since replaced,
// idle-reaped or closed (entry removed or generation bumped) are ignored, so a
// late "disconnected" from an old client cannot clobber a newer client's state.
func (e *Engine) lspClientStatusHandler(ent *lspEntry, gen uint64) func(status string) {
	return func(status string) {
		e.lspMu.Lock()
		if e.lspEntries[ent.key] != ent || ent.gen != gen {
			e.lspMu.Unlock()
			return
		}
		name := ent.cfg.Name
		if name == "" {
			name = ent.serverKey
		}
		ent.status = status
		if status == "disconnected" {
			ent.client = nil
			ent.starting = false
		}
		e.lspMu.Unlock()
		if status == "disconnected" || strings.HasPrefix(status, "error:") {
			e.Log("warn", "LSP · "+name, "语言服务器状态变化", status)
		}
		e.notifyChange()
	}
}

// LSPStatus returns the human-readable status of the primary workspace LSP server.
func (e *Engine) LSPStatus() string {
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	if ent := e.lspEntries[e.lspPrimaryKey]; ent != nil && ent.status != "" {
		return ent.status
	}
	for _, key := range e.lspConfigOrd {
		if ent := e.lspEntries[key]; ent != nil && ent.status != "" {
			return ent.status
		}
	}
	return "idle"
}

// LSPStatusForDoc returns the server display name and live status for doc's
// language, owning workspace root, and any auto-detected Go build tags.
func (e *Engine) LSPStatusForDoc(doc *Document) (name, status string) {
	if doc == nil {
		return "", ""
	}
	return e.lspStatusForLangInRootWithTags(doc.LanguageID, e.RootDirForPath(doc.AbsPath), e.docLSPBuildTags(doc))
}

// LSPStatusForLanguage returns the server display name and live status for a
// document LanguageID (e.g. "typescript" -> ("vtsls", "ready")).
func (e *Engine) LSPStatusForLanguage(langID string) (name, status string) {
	return e.lspStatusForLangInRootWithTags(langID, e.rootDir, "")
}

func (e *Engine) lspStatusForLangInRootWithTags(langID, rootDir, buildTags string) (name, status string) {
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	key := e.lspLangToKey[strings.ToLower(strings.TrimSpace(langID))]
	if key == "" {
		return "", ""
	}
	cfg, ok := e.lspConfigs[key]
	if !ok {
		return "", ""
	}
	name = cfg.Name
	if name == "" {
		name = cfg.Command
	}
	if buildTags != "" {
		name = fmt.Sprintf("%s (-tags=%s)", name, buildTags)
	}
	entryKey := e.lspEntryKeyWithTags(rootDir, key, buildTags)
	if ent := e.lspEntries[entryKey]; ent != nil && ent.status != "" {
		return name, ent.status
	}
	if buildTags == "" && entryKey != key {
		if ent := e.lspEntries[key]; ent != nil && ent.status != "" {
			return name, ent.status
		}
	}
	return name, "idle"
}

// LSPProgressForLanguage returns the active $/progress work-done summary for the
// language server handling langID (e.g. "Loading packages..."), or "" when idle.
func (e *Engine) LSPProgressForLanguage(langID string) string {
	client := e.getLSPForLang(langID)
	if client == nil {
		return ""
	}
	return client.ProgressStatus()
}

// LSPProgressForDoc returns the active $/progress work-done summary for doc's
// language server, or "" when idle.
func (e *Engine) LSPProgressForDoc(doc *Document) string {
	client := e.getLSPForDoc(doc)
	if client == nil {
		return ""
	}
	return client.ProgressStatus()
}

// LSPServerStates returns all configured language servers in display order along
// with binary installation detection and live connection status.
func (e *Engine) LSPServerStates() []LSPServerState {
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	out := make([]LSPServerState, 0, len(e.lspConfigOrd))
	for _, key := range e.lspConfigOrd {
		cfg, ok := e.lspConfigs[key]
		if !ok {
			continue
		}
		status := "idle"
		active := false
		if ent := e.lspEntries[key]; ent != nil {
			if ent.status != "" {
				status = ent.status
			}
			active = ent.client != nil
		}
		out = append(out, LSPServerState{
			Key:         key,
			Name:        cfg.Name,
			Command:     cfg.Command,
			Args:        append([]string(nil), cfg.Args...),
			LanguageIDs: cfg.AllLanguageIDs(),
			Extensions:  append([]string(nil), cfg.Extensions...),
			Installed:   lsp.ResolveBinary(cfg.Command) != "",
			Status:      status,
			Active:      active,
		})
	}
	return out
}

// HasActiveLSPForDoc reports whether an active LSP client is running for doc.
func (e *Engine) HasActiveLSPForDoc(doc *Document) bool {
	return e.getLSPForDoc(doc) != nil
}

// IsLSPReadyForDoc reports whether doc's language server is running and ready.
func (e *Engine) IsLSPReadyForDoc(doc *Document) bool {
	if doc == nil {
		return false
	}
	_, status := e.LSPStatusForDoc(doc)
	return e.getLSPForDoc(doc) != nil && (strings.Contains(status, "ready") || strings.Contains(status, "connected"))
}

func (e *Engine) serverKeyForLang(langID string) string {
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	return e.lspLangToKey[strings.ToLower(strings.TrimSpace(langID))]
}

// LSPKeyForLanguage returns the canonical configured LSP routing key (e.g. "java",
// "typescript", "python", "rust", "go") for a document LanguageID.
func (e *Engine) LSPKeyForLanguage(langID string) string {
	return e.serverKeyForLang(langID)
}

func (e *Engine) getLSPForLang(langID string) *lsp.Client {
	return e.getLSPForLangInRoot(langID, e.rootDir)
}

func (e *Engine) getLSPForLangInRoot(langID, rootDir string) *lsp.Client {
	return e.getLSPForLangInRootWithTags(langID, rootDir, "")
}

func (e *Engine) getLSPForLangInRootWithTags(langID, rootDir, buildTags string) *lsp.Client {
	e.lspMu.RLock()
	key := e.lspLangToKey[strings.ToLower(strings.TrimSpace(langID))]
	if key == "" {
		e.lspMu.RUnlock()
		return nil
	}
	entryKey := e.lspEntryKeyWithTags(rootDir, key, buildTags)
	ent := e.lspEntries[entryKey]
	var c *lsp.Client
	if ent != nil {
		c = ent.client
	}
	e.lspMu.RUnlock()
	return c
}

func (e *Engine) getLSPForDoc(doc *Document) *lsp.Client {
	if doc == nil || doc.VirtualURI != "" {
		return nil
	}
	return e.getLSPForLangInRootWithTags(doc.LanguageID, e.RootDirForPath(doc.AbsPath), e.docLSPBuildTags(doc))
}

func (e *Engine) isLSPStartingForDoc(doc *Document) bool {
	if doc == nil {
		return false
	}
	rootDir := e.RootDirForPath(doc.AbsPath)
	buildTags := e.docLSPBuildTags(doc)
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	key := e.lspLangToKey[strings.ToLower(strings.TrimSpace(doc.LanguageID))]
	if key == "" {
		return false
	}
	ent := e.lspEntries[e.lspEntryKeyWithTags(rootDir, key, buildTags)]
	return ent != nil && ent.starting
}

// waitForLSP returns the active LSP client for doc, triggering lazy startup and
// waiting briefly if the server is currently starting up so explicit navigation
// actions (Cmd+Click, Cmd+B, Implementations) succeed seamlessly right after open.
func (e *Engine) waitForLSP(ctx context.Context, doc *Document) *lsp.Client {
	if doc == nil {
		return nil
	}
	if client := e.getLSPForDoc(doc); client != nil {
		return client
	}
	e.EnsureLSPForDoc(doc)
	if client := e.getLSPForDoc(doc); client != nil {
		return client
	}
	if !e.isLSPStartingForDoc(doc) {
		return nil
	}
	ticker := time.NewTicker(60 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return e.getLSPForDoc(doc)
		case <-ticker.C:
			if client := e.getLSPForDoc(doc); client != nil {
				return client
			}
			if !e.isLSPStartingForDoc(doc) {
				return nil
			}
		}
	}
}

func (e *Engine) getLSPForPath(absPath string) *lsp.Client {
	return e.getLSPForLangInRoot(e.detectLanguageIDForPath(absPath), e.RootDirForPath(absPath))
}

func (e *Engine) allActiveLSPs() []*lsp.Client {
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	out := make([]*lsp.Client, 0, len(e.lspEntries))
	seen := make(map[*lsp.Client]bool, len(e.lspEntries))
	for _, key := range e.lspConfigOrd {
		if ent := e.lspEntries[key]; ent != nil && ent.client != nil && !seen[ent.client] {
			seen[ent.client] = true
			out = append(out, ent.client)
		}
	}
	for _, ent := range e.lspEntries {
		if ent != nil && ent.client != nil && !seen[ent.client] {
			seen[ent.client] = true
			out = append(out, ent.client)
		}
	}
	return out
}

func (e *Engine) lspNotReadyError(doc *Document) error {
	if doc != nil {
		if name, status := e.LSPStatusForDoc(doc); name != "" {
			if status != "" && status != "idle" && status != "hibernated" {
				return fmt.Errorf("%s is not ready (%s)", name, status)
			}
			return fmt.Errorf("%s is not running", name)
		}
		return fmt.Errorf("no LSP server configured for %s", doc.LanguageID)
	}
	return errors.New("lsp server is not running")
}

func (e *Engine) wrapLSPDiagnosticsHandler(entryKey string, ent *lspEntry, gen uint64) func(uri string, diags []lsp.Diagnostic) {
	return func(uri string, diags []lsp.Diagnostic) {
		e.lspMu.RLock()
		active := e.lspEntries[entryKey] == ent && ent.gen == gen
		e.lspMu.RUnlock()
		if !active {
			return
		}
		absPath := filepath.Clean(lsp.URIToPath(uri))
		e.mu.RLock()
		doc := e.docs[absPath]
		var orig DocumentOrigin
		var ver uint64
		if doc != nil {
			doc.mu.Lock()
			orig = doc.origin
			doc.mu.Unlock()
			if doc.Buffer != nil {
				ver = doc.Buffer.Version()
			}
		}
		e.mu.RUnlock()
		if doc != nil {
			if doc.IsDetached() || e.verifyDocumentOrigin(orig, absPath) != nil {
				e.evictDriftedDocument(absPath, doc, orig, ver)
				return
			}
		}
		e.handleDiagnostics(uri, diags)
	}
}

func (e *Engine) handleDiagnostics(uri string, diags []lsp.Diagnostic) {
	absPath := filepath.Clean(lsp.URIToPath(uri))
	e.mu.Lock()
	if len(diags) == 0 {
		delete(e.diags, absPath)
	} else {
		e.diags[absPath] = slices.Clone(diags)
	}
	e.mu.Unlock()
	e.notifyChange()
}

// ResolvePath resolves either a workspace-relative (including multi-root
// "<rootAlias>/..." virtual paths) or absolute path safely.
func (e *Engine) ResolvePath(path string) (string, string, error) {
	if isEmptyEnginePath(path) {
		return "", "", errors.New("path is empty")
	}
	if trimmed := strings.TrimSpace(path); deps.IsZipURI(trimmed) {
		archive, inner, ok := deps.ParseZipURI(trimmed)
		if !ok || inner == "" {
			return "", "", fmt.Errorf("%w: %q", deps.ErrInvalidZipURI, path)
		}
		return deps.FormatZipURI(archive, inner), zipDisplayRelPath(archive, inner), nil
	}
	if filepath.IsAbs(path) {
		abs := safeCleanEnginePath(path)
		return abs, e.VirtualRelPath(abs), nil
	}
	roots := e.WorkspaceRoots()
	if len(roots) > 1 {
		slash := strings.TrimPrefix(filepath.ToSlash(path), "./")
		slash = strings.TrimSuffix(slash, "/")
		head, rest, hasRest := strings.Cut(slash, "/")
		for _, r := range roots {
			if head == r.Name {
				abs := r.Dir
				if hasRest && rest != "" {
					abs = safeCleanEnginePath(joinRawDirRel(r.Dir, filepath.FromSlash(rest)))
				}
				return abs, e.VirtualRelPath(abs), nil
			}
		}
	}
	abs := safeCleanEnginePath(joinRawDirRel(e.rootDir, filepath.FromSlash(path)))
	return abs, e.VirtualRelPath(abs), nil
}

// SetActiveCursor records the active file and 1-based cursor position from the GUI.
func (e *Engine) SetActiveCursor(absPath string, line, col int) {
	clean := cleanDocKey(absPath)
	e.mu.Lock()
	e.activeFile = clean
	e.cursorLine = line
	e.cursorCol = col
	e.mu.Unlock()
}

// GetOrOpenDocument loads a file into a shared Document (with editor.Buffer) and
// notifies the language server via textDocument/didOpen if applicable.
// Files exceeding MaxLSPFileBytes are opened safely with doc.LargeFile=true while
// skipping LSP DidOpen/DidChange; binary files are flagged doc.BinaryFile=true
// with empty buffers and skipped from LSP.
func (e *Engine) GetOrOpenDocument(path string) (*Document, error) {
	return e.getOrOpenDocument(path, false)
}

// GetOrOpenDocumentDeferredLSP loads a file into the shared Document cache without
// immediately starting an LSP or sending textDocument/didOpen. Used by session restore
// for background tabs so cold tabs stay hibernated until activated.
func (e *Engine) GetOrOpenDocumentDeferredLSP(path string) (*Document, error) {
	return e.getOrOpenDocument(path, true)
}

func (e *Engine) ensureZipDocOrigin(doc *Document) {
	if e == nil || doc == nil {
		return
	}
	doc.mu.Lock()
	if doc.openGen == 0 {
		gen := e.docOpenGen.Add(1)
		doc.openGen = gen
		doc.origin = DocumentOrigin{
			Kind:           DocOriginZip,
			AbsPath:        doc.AbsPath,
			CanonicalPath:  doc.VirtualURI,
			OpenGeneration: gen,
		}
	}
	doc.mu.Unlock()
}

func (e *Engine) captureDocumentOrigin(abs string) (DocumentOrigin, error) {
	if isEmptyEnginePath(abs) {
		return DocumentOrigin{}, errors.New("path is empty")
	}
	if deps.IsZipURI(abs) {
		return DocumentOrigin{
			Kind:          DocOriginZip,
			AbsPath:       abs,
			CanonicalPath: abs,
		}, nil
	}
	if e == nil {
		canonAbs, _ := canonicalizePathWithAncestors(abs)
		return DocumentOrigin{
			Kind:          DocOriginExternalReadOnly,
			AbsPath:       abs,
			CanonicalPath: canonAbs,
		}, nil
	}
	for attempt := 0; attempt < maxRootSnapshotAttempts; attempt++ {
		wsRoots, ver := e.workspaceRootsWithVersion()
		isExt := e.IsExternalPath(abs)
		lexRoot, _, hasLex := e.rootForAbsPathInList(wsRoots, abs)
		canonAbs, hasCanon := canonicalizePathWithAncestors(abs)
		physRoot, _, hasPhys := e.matchWorkspaceRootByAbsPath(wsRoots, abs)

		kind := DocOriginWorkspace
		if isExt {
			kind = DocOriginExternalReadOnly
		}

		if !hasLex && !hasPhys {
			if e.WorkspaceRootsVersion() != ver {
				continue
			}
			return DocumentOrigin{
				Kind:          DocOriginExternalReadOnly,
				AbsPath:       abs,
				CanonicalPath: canonAbs,
			}, nil
		}

		if hasLex && hasPhys && sameDirPath(lexRoot.Dir, physRoot.Dir) {
			rootID, err := e.captureRootIdentityPhysical(lexRoot.Name, lexRoot.Dir, ver, lexRoot.attachSeq, true)
			if err != nil {
				return DocumentOrigin{}, err
			}
			if e.WorkspaceRootsVersion() != ver {
				continue
			}
			if err := e.VerifyPathInRootIdentity(abs, rootID); err != nil {
				return DocumentOrigin{}, err
			}
			return DocumentOrigin{
				Kind:          kind,
				Root:          rootID,
				AbsPath:       abs,
				CanonicalPath: canonAbs,
				HasRoot:       true,
			}, nil
		}

		if hasLex && hasPhys {
			lexID, err := e.captureRootIdentityPhysical(lexRoot.Name, lexRoot.Dir, ver, lexRoot.attachSeq, true)
			if err != nil {
				return DocumentOrigin{}, err
			}
			physID, err := e.captureRootIdentityPhysical(physRoot.Name, physRoot.Dir, ver, physRoot.attachSeq, true)
			if err != nil {
				return DocumentOrigin{}, err
			}
			if e.WorkspaceRootsVersion() != ver {
				continue
			}
			if err := e.VerifyLeafPathInRootIdentity(abs, lexID); err != nil {
				return DocumentOrigin{}, err
			}
			if err := e.VerifyRootIdentity(physID); err != nil {
				return DocumentOrigin{}, err
			}
			if !hasCanon {
				return DocumentOrigin{}, fmt.Errorf("cannot resolve canonical path for %s", abs)
			}
			if _, within := pathWithinDir(physID.CanonDir, canonAbs); !within {
				return DocumentOrigin{}, fmt.Errorf("symlink target %s escapes workspace root %s", abs, physID.RootID)
			}
			return DocumentOrigin{
				Kind:          kind,
				Root:          physID,
				AbsPath:       abs,
				CanonicalPath: canonAbs,
				HasRoot:       true,
				linkRoot:      lexID,
				hasLinkRoot:   true,
			}, nil
		}

		if hasLex {
			lexID, err := e.captureRootIdentityPhysical(lexRoot.Name, lexRoot.Dir, ver, lexRoot.attachSeq, true)
			if err != nil {
				return DocumentOrigin{}, err
			}
			if e.WorkspaceRootsVersion() != ver {
				continue
			}
			if err := e.VerifyLeafPathInRootIdentity(abs, lexID); err != nil {
				return DocumentOrigin{}, err
			}
			return DocumentOrigin{
				Kind:                  kind,
				Root:                  lexID,
				AbsPath:               abs,
				CanonicalPath:         canonAbs,
				HasRoot:               true,
				externalSymlinkTarget: true,
			}, nil
		}

		physID, err := e.captureRootIdentityPhysical(physRoot.Name, physRoot.Dir, ver, physRoot.attachSeq, true)
		if err != nil {
			return DocumentOrigin{}, err
		}
		if e.WorkspaceRootsVersion() != ver {
			continue
		}
		if err := e.VerifyPathInRootIdentity(abs, physID); err != nil {
			return DocumentOrigin{}, err
		}
		return DocumentOrigin{
			Kind:          kind,
			Root:          physID,
			AbsPath:       abs,
			CanonicalPath: canonAbs,
			HasRoot:       true,
		}, nil
	}
	return DocumentOrigin{}, fmt.Errorf("workspace roots changed concurrently while capturing origin for %s", abs)
}

func (e *Engine) verifyDocumentOrigin(origin DocumentOrigin, abs string) error {
	switch origin.Kind {
	case DocOriginZip, DocOriginPreview:
		return nil
	case "":
		return fmt.Errorf("%w: missing document origin for %s", ErrDocumentOriginDrifted, abs)
	case DocOriginExternalReadOnly:
		if !origin.HasRoot {
			if e != nil && !isEmptyEnginePath(abs) && !e.IsExternalPath(abs) {
				return fmt.Errorf("%w: external document %s is now inside a workspace root", ErrDocumentOriginDrifted, abs)
			}
			return nil
		}
	}
	if !origin.HasRoot || !origin.Root.Active {
		return fmt.Errorf("%w: incomplete workspace root identity for %s", ErrDocumentOriginDrifted, abs)
	}
	if origin.hasLinkRoot {
		if err := e.VerifyLeafPathInRootIdentity(abs, origin.linkRoot); err != nil {
			return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
		}
		if err := e.VerifyRootIdentity(origin.Root); err != nil {
			return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
		}
		canonNow, ok := canonicalizePathWithAncestors(abs)
		if !ok || isEmptyEnginePath(canonNow) {
			return fmt.Errorf("%w: cannot resolve symlink target for %s", ErrDocumentOriginDrifted, abs)
		}
		if _, within := pathWithinDir(origin.Root.CanonDir, canonNow); !within {
			return fmt.Errorf("%w: symlink target %s moved outside root %s", ErrDocumentOriginDrifted, abs, origin.Root.RootID)
		}
		return nil
	}
	if origin.externalSymlinkTarget {
		if err := e.VerifyLeafPathInRootIdentity(abs, origin.Root); err != nil {
			return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
		}
		return nil
	}
	if err := e.VerifyRootIdentity(origin.Root); err != nil {
		return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
	}
	if err := e.VerifyPathInRootIdentity(abs, origin.Root); err != nil {
		return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
	}
	return nil
}

func (e *Engine) hasDifferentLiveDocOnClient(absPath string, closedDoc *Document, client *lsp.Client) bool {
	if e == nil || client == nil || absPath == "" {
		return false
	}
	e.mu.RLock()
	cur := e.docs[absPath]
	if cur != nil && cur != closedDoc {
		cur.mu.Lock()
		sameClient := cur.lspClient == client
		cur.mu.Unlock()
		e.mu.RUnlock()
		return sameClient
	}
	e.mu.RUnlock()
	return false
}

// evictDriftedDocument removes a drifted document from active caches under
// Engine.mu, quarantines dirty buffers into e.detachedDocs (preserving unsaved
// user edits without exposing or saving them into a replacement root), and
// clears stale active/LSP/AI/diagnostic bindings outside Engine.mu.
func (e *Engine) evictDriftedDocument(abs string, doc *Document, expectedOrigin DocumentOrigin, observedVer uint64) (evicted bool, wasDirty bool) {
	if e == nil || doc == nil || abs == "" {
		return false, false
	}
	var (
		client    *lsp.Client
		uri       string
		aiRemoved bool
		langID    string
		buildTags string
		oldRoot   string
	)
	e.mu.Lock()
	cur := e.docs[abs]
	if cur != doc {
		e.mu.Unlock()
		return false, false
	}
	doc.mu.Lock()
	curGen := doc.origin.OpenGeneration
	if curGen != expectedOrigin.OpenGeneration {
		doc.mu.Unlock()
		e.mu.Unlock()
		return false, false
	}
	client = doc.lspClient
	uri = doc.URI
	langID = doc.LanguageID
	if doc.origin.HasRoot {
		oldRoot = doc.origin.Root.RawDir
	}
	doc.lspClient = nil
	doc.lspVersion = 0
	doc.lastSyncedVer = 0
	doc.lspOpenGen = 0
	doc.mu.Unlock()

	dirtyNow := doc.Dirty()
	if !dirtyNow && doc.Buffer != nil && observedVer != 0 && doc.Buffer.Version() != observedVer {
		dirtyNow = true
	}

	delete(e.docs, abs)
	delete(e.compCache, abs)
	delete(e.diags, abs)
	if e.activeFile == abs {
		e.activeFile = ""
		e.cursorLine = 0
		e.cursorCol = 0
	}
	if e.aiEdited[abs] != nil || e.aiBaselines[abs] != nil {
		delete(e.aiEdited, abs)
		delete(e.aiBaselines, abs)
		aiRemoved = true
	}
	doc.agentDiff = nil
	doc.detached.Store(true)
	doc.sourceStale.Store(true)
	if dirtyNow {
		already := false
		for _, d := range e.detachedDocs {
			if d == doc || (curGen != 0 && d.openGen == curGen) {
				already = true
				break
			}
		}
		if !already {
			e.detachedDocs = append(e.detachedDocs, doc)
		}
	}
	e.mu.Unlock()

	e.clearPostfixCache(abs)
	e.clearGoIfaceCache(abs)
	e.ifaceGutter.clearPath(abs)
	e.releaseEditorFiles(doc, "")
	if client != nil && uri != "" && !e.hasDifferentLiveDocOnClient(abs, doc, client) {
		_ = client.DidClose(uri)
	}
	if oldRoot == "" {
		oldRoot = e.RootDirForPath(abs)
	}
	buildTags = e.docLSPBuildTags(doc)
	e.maybeScheduleIdleLSPReapInRootWithTags(langID, oldRoot, buildTags)
	if aiRemoved {
		e.scheduleCheckpointSave()
	}
	return true, dirtyNow
}

// verifyCachedDocForPath looks up e.docs[abs] and verifies its DocumentOrigin
// outside Engine.mu. If the cached document's root has drifted, it is evicted
// (or quarantined to detachedDocs if dirty) and (nil, false) is returned.
func (e *Engine) verifyCachedDocForPath(abs string) (*Document, bool) {
	if e == nil || isEmptyEnginePath(abs) {
		return nil, false
	}
	e.mu.RLock()
	doc, ok := e.docs[abs]
	var orig DocumentOrigin
	var ver uint64
	if ok && doc != nil {
		doc.mu.Lock()
		orig = doc.origin
		if orig.Kind == "" && doc.VirtualURI != "" && deps.IsZipURI(doc.VirtualURI) {
			orig = DocumentOrigin{
				Kind:           DocOriginZip,
				AbsPath:        doc.AbsPath,
				CanonicalPath:  doc.VirtualURI,
				OpenGeneration: doc.openGen,
			}
		}
		doc.mu.Unlock()
		if doc.Buffer != nil {
			ver = doc.Buffer.Version()
		}
	}
	e.mu.RUnlock()
	if !ok || doc == nil {
		return nil, false
	}
	if doc.IsDetached() || e.verifyDocumentOrigin(orig, abs) != nil {
		e.evictDriftedDocument(abs, doc, orig, ver)
		return nil, false
	}
	return doc, true
}

// verifyLiveDocument proves that doc is still the current non-detached entry in
// e.docs and its physical DocumentOrigin remains valid on disk.
func (e *Engine) verifyLiveDocument(doc *Document) error {
	if e == nil || doc == nil {
		return errors.New("document is nil")
	}
	if doc.IsDetached() {
		return ErrDocumentDetached
	}
	e.mu.RLock()
	doc.mu.Lock()
	abs := doc.AbsPath
	orig := doc.origin
	if orig.Kind == "" && doc.VirtualURI != "" && deps.IsZipURI(doc.VirtualURI) {
		orig = DocumentOrigin{
			Kind:           DocOriginZip,
			AbsPath:        doc.AbsPath,
			CanonicalPath:  doc.VirtualURI,
			OpenGeneration: doc.openGen,
		}
	}
	doc.mu.Unlock()
	cur := e.docs[abs]
	e.mu.RUnlock()
	if cur != doc {
		return ErrDocumentDetached
	}
	var ver uint64
	if doc.Buffer != nil {
		ver = doc.Buffer.Version()
	}
	if err := e.verifyDocumentOrigin(orig, abs); err != nil {
		e.evictDriftedDocument(abs, doc, orig, ver)
		return err
	}
	return nil
}

// DocumentOriginForPath returns the captured DocumentOrigin for the currently
// open document at absPath, if open and not detached.
func (e *Engine) DocumentOriginForPath(absPath string) (DocumentOrigin, bool) {
	if e == nil || isEmptyEnginePath(absPath) {
		return DocumentOrigin{}, false
	}
	var clean string
	if trimmed := strings.TrimSpace(absPath); deps.IsZipURI(trimmed) {
		clean = cleanDocKey(trimmed)
	} else if filepath.IsAbs(absPath) {
		clean = safeCleanEnginePath(absPath)
	} else if resolved, _, err := e.ResolvePath(absPath); err == nil {
		clean = resolved
	} else {
		clean = safeCleanEnginePath(absPath)
	}
	e.mu.RLock()
	doc := e.docs[clean]
	var orig DocumentOrigin
	if doc != nil && !doc.IsDetached() {
		doc.mu.Lock()
		orig = doc.origin
		if orig.Kind == "" && doc.VirtualURI != "" && deps.IsZipURI(doc.VirtualURI) {
			orig = DocumentOrigin{
				Kind:           DocOriginZip,
				AbsPath:        doc.AbsPath,
				CanonicalPath:  doc.VirtualURI,
				OpenGeneration: doc.openGen,
			}
		}
		doc.mu.Unlock()
		e.mu.RUnlock()
		return orig, true
	}
	e.mu.RUnlock()
	return DocumentOrigin{}, false
}

// VerifyOpenDocumentRoot proves that if absPath is currently cached in e.docs,
// its DocumentOrigin strictly matches expectedRoot (same Engine, RootID,
// attachSeq, physical directory, and Git identity) and remains valid on disk.
// Any drifted cached document is evicted/detached before returning an error.
// When absPath is not open in e.docs, verifies that absPath belongs to
// expectedRoot on disk.
func (e *Engine) VerifyOpenDocumentRoot(absPath string, expectedRoot RootIdentity) error {
	if e == nil {
		return errors.New("workspace engine unavailable")
	}
	if !expectedRoot.Active {
		return errors.New("expected root identity is inactive")
	}
	if err := e.VerifyRootIdentity(expectedRoot); err != nil {
		return err
	}
	var clean string
	if filepath.IsAbs(absPath) {
		clean = safeCleanEnginePath(absPath)
	} else {
		resolved, _, err := e.ResolvePath(absPath)
		if err != nil {
			return err
		}
		clean = resolved
	}

	e.mu.RLock()
	doc := e.docs[clean]
	var orig DocumentOrigin
	var ver uint64
	if doc != nil {
		doc.mu.Lock()
		orig = doc.origin
		doc.mu.Unlock()
		if doc.Buffer != nil {
			ver = doc.Buffer.Version()
		}
	}
	e.mu.RUnlock()

	if doc == nil {
		return e.VerifyPathInRootIdentity(clean, expectedRoot)
	}
	if doc.IsDetached() {
		return ErrDocumentDetached
	}
	if !orig.HasRoot || !orig.Root.Active {
		e.evictDriftedDocument(clean, doc, orig, ver)
		return fmt.Errorf("%w: open document %s has no workspace root binding", ErrDocumentOriginDrifted, clean)
	}
	rootMatches := false
	if expectedRoot.registered && orig.Root.registered {
		rootMatches = strictRegisteredRootMatch(e, orig.Root, expectedRoot)
	} else {
		rootMatches = orig.Root.SamePhysicalRoot(expectedRoot)
	}
	if !rootMatches {
		if e.verifyDocumentOrigin(orig, clean) != nil {
			e.evictDriftedDocument(clean, doc, orig, ver)
		}
		return fmt.Errorf("%w: open document %s belongs to a different physical root", ErrDocumentOriginDrifted, clean)
	}
	if err := e.verifyDocumentOrigin(orig, clean); err != nil {
		e.evictDriftedDocument(clean, doc, orig, ver)
		return err
	}
	return nil
}

// DetachedDirtyDocuments returns a snapshot of dirty documents that were
// quarantined when their owning workspace root changed or was replaced, so the
// user can inspect, SaveAs, recover, or explicitly discard them.
func (e *Engine) DetachedDirtyDocuments() []*Document {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	out := make([]*Document, len(e.detachedDocs))
	copy(out, e.detachedDocs)
	e.mu.RUnlock()
	return out
}

// DiscardDetachedDocument removes the quarantined dirty document with
// OpenGeneration == openGen from the detached recovery list.
func (e *Engine) DiscardDetachedDocument(openGen uint64) bool {
	if e == nil || openGen == 0 {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, d := range e.detachedDocs {
		if d != nil && d.openGen == openGen {
			e.detachedDocs = slices.Delete(e.detachedDocs, i, i+1)
			return true
		}
	}
	return false
}

func (e *Engine) lockFSMutation(ctx context.Context) (func(), error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	e.fsMutMu.Lock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			e.fsMutMu.Unlock()
			return nil, err
		}
	}
	return e.fsMutMu.Unlock, nil
}

func writeFileInVerifiedRoot(root RootIdentity, absPath string, data []byte) error {
	if !root.Active || root.DirInfo == nil || isEmptyEnginePath(root.CanonDir) {
		return fmt.Errorf("%w: missing active root identity", ErrDocumentOriginDrifted)
	}
	canonTarget, ok := canonicalizePathWithAncestors(absPath)
	if !ok || isEmptyEnginePath(canonTarget) {
		return fmt.Errorf("%w: cannot resolve target path %s", ErrDocumentOriginDrifted, absPath)
	}
	rel, within := pathWithinDir(root.CanonDir, canonTarget)
	if !within || rel == "" {
		return fmt.Errorf("%w: target path %s escapes root %s", ErrDocumentOriginDrifted, absPath, root.RootID)
	}
	rootHandle, err := os.OpenRoot(root.CanonDir)
	if err != nil {
		return err
	}
	defer rootHandle.Close()
	curRootInfo, err := rootHandle.Stat(".")
	if err != nil || !curRootInfo.IsDir() || !os.SameFile(curRootInfo, root.DirInfo) {
		return fmt.Errorf("%w: workspace root %s directory identity changed", ErrDocumentOriginDrifted, root.RootID)
	}
	parentRel := filepath.Dir(filepath.FromSlash(rel))
	base := filepath.Base(filepath.FromSlash(rel))
	targetHandle := rootHandle
	if parentRel != "." && parentRel != "" {
		subHandle, err := rootHandle.OpenRoot(parentRel)
		if err != nil {
			return err
		}
		defer subHandle.Close()
		targetHandle = subHandle
	}
	f, err := targetHandle.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, wErr := f.Write(data); wErr != nil {
		_ = f.Close()
		return wErr
	}
	return f.Close()
}

func (e *Engine) getOrOpenDocument(path string, deferLSP bool) (*Document, error) {
	if trimmed := strings.TrimSpace(path); deps.IsZipURI(trimmed) {
		doc, err := e.openZipDocument(trimmed)
		if err == nil && doc != nil {
			e.ensureZipDocOrigin(doc)
		}
		return doc, err
	}
	abs, rel, err := e.ResolvePath(path)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 3; attempt++ {
		// Fast path: check cached document and verify its DocumentOrigin outside Engine.mu.
		e.mu.RLock()
		cached, ok := e.docs[abs]
		var cachedOrigin DocumentOrigin
		var cachedVer uint64
		if ok && cached != nil {
			cached.mu.Lock()
			cachedOrigin = cached.origin
			cached.mu.Unlock()
			if cached.Buffer != nil {
				cachedVer = cached.Buffer.Version()
			}
		}
		e.mu.RUnlock()

		if ok && cached != nil {
			if !cached.IsDetached() && e.verifyDocumentOrigin(cachedOrigin, abs) == nil {
				return cached, nil
			}
			e.evictDriftedDocument(abs, cached, cachedOrigin, cachedVer)
		}

		// Fresh load: capture DocumentOrigin BEFORE reading file bytes from disk.
		origin, err := e.captureDocumentOrigin(abs)
		if err != nil {
			return nil, fmt.Errorf("verify root for %s: %w", rel, err)
		}

		meta, err := InspectFile(abs)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}

		var text string
		var diskSize, diskModNano int64
		if !meta.BinaryFile {
			data, rErr := os.ReadFile(abs)
			if rErr != nil {
				return nil, fmt.Errorf("read %s: %w", rel, rErr)
			}
			meta.SizeBytes = int64(len(data))
			meta.LargeFile = IsLargeFile(meta.SizeBytes)
			if info, sErr := os.Stat(abs); sErr == nil && !info.IsDir() && info.Size() == meta.SizeBytes {
				diskSize = info.Size()
				diskModNano = info.ModTime().UnixNano()
			}
			if IsBinaryBytes(data) {
				meta.BinaryFile = true
			} else {
				text = string(data)
			}
		}

		// Re-verify DocumentOrigin AFTER reading file bytes from disk.
		if err := e.verifyDocumentOrigin(origin, abs); err != nil {
			if attempt < 2 {
				continue
			}
			return nil, fmt.Errorf("root changed while reading %s: %w", rel, err)
		}

		orig := editor.NewBuffer(text)
		buf := editor.NewBuffer(text)
		if !meta.BinaryFile && !meta.LargeFile {
			if lang := EditorLanguageForText(filepath.Base(abs), text); lang != nil {
				orig.SetLanguage(lang)
				buf.SetLanguage(lang)
			}
		}

		gen := e.docOpenGen.Add(1)
		origin.OpenGeneration = gen

		doc := &Document{
			AbsPath:          abs,
			RelPath:          rel,
			URI:              lsp.PathToURI(abs),
			LanguageID:       e.detectLanguageIDForPath(abs),
			LargeFile:        meta.LargeFile,
			BinaryFile:       meta.BinaryFile,
			ExternalReadOnly: origin.Kind == DocOriginExternalReadOnly || e.IsExternalPath(abs),
			SizeBytes:        meta.SizeBytes,
			diskSize:         diskSize,
			diskModNano:      diskModNano,
			diskSavedVer:     buf.Version(),
			hasDiskSavedVer:  !meta.BinaryFile,
			Original:         orig,
			Buffer:           buf,
			origin:           origin,
			openGen:          gen,
		}

		// Lock double-check install path: also verify origin if another goroutine won the race.
		e.mu.Lock()
		if existing, exists := e.docs[abs]; exists && existing != nil {
			existing.mu.Lock()
			existOrigin := existing.origin
			existing.mu.Unlock()
			var existVer uint64
			if existing.Buffer != nil {
				existVer = existing.Buffer.Version()
			}
			e.mu.Unlock()
			if !existing.IsDetached() && e.verifyDocumentOrigin(existOrigin, abs) == nil {
				return existing, nil
			}
			e.evictDriftedDocument(abs, existing, existOrigin, existVer)
			continue
		}
		e.docs[abs] = doc
		if e.activeFile == "" {
			e.activeFile = abs
			e.cursorLine = 1
			e.cursorCol = 1
		}
		e.mu.Unlock()

		if !deferLSP && doc.smallText() {
			e.EnsureLSPForDoc(doc)
			e.syncDocToLSP(doc)
		}
		return doc, nil
	}
	return nil, fmt.Errorf("%w: concurrent root change while opening %s", ErrDocumentOriginDrifted, rel)
}

// OpenReadOnlyPreviewDocument reads absPath from disk into a fresh, detached
// read-only *Document without registering or mutating anything in e.docs.
// ExternalReadOnly and VirtualURI are initialized before return so callers can
// render worktree or review previews without racing on shared Engine documents
// or flipping an open workspace document to read-only.
func (e *Engine) OpenReadOnlyPreviewDocument(absPath string) (*Document, error) {
	if isEmptyEnginePath(absPath) {
		return nil, errors.New("path is empty")
	}
	if trimmed := strings.TrimSpace(absPath); deps.IsZipURI(trimmed) {
		return nil, fmt.Errorf("zip URI not supported for read-only preview: %q", trimmed)
	}

	var cleanAbs string
	if filepath.IsAbs(absPath) {
		cleanAbs = safeCleanEnginePath(absPath)
	} else if e != nil {
		resolved, _, err := e.ResolvePath(absPath)
		if err != nil {
			return nil, err
		}
		cleanAbs = safeCleanEnginePath(resolved)
	} else {
		cleanAbs = safeCleanEnginePath(makeAbsRawEnginePath(absPath))
	}

	rel := filepath.Base(cleanAbs)
	if e != nil {
		rel = e.VirtualRelPath(cleanAbs)
	}

	meta, err := InspectFile(cleanAbs)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}

	var text string
	var diskSize, diskModNano int64
	if !meta.BinaryFile {
		data, rErr := os.ReadFile(cleanAbs)
		if rErr != nil {
			return nil, fmt.Errorf("read %s: %w", rel, rErr)
		}
		meta.SizeBytes = int64(len(data))
		meta.LargeFile = IsLargeFile(meta.SizeBytes)
		if info, sErr := os.Stat(cleanAbs); sErr == nil && !info.IsDir() && info.Size() == meta.SizeBytes {
			diskSize = info.Size()
			diskModNano = info.ModTime().UnixNano()
		}
		if IsBinaryBytes(data) {
			meta.BinaryFile = true
		} else {
			text = string(data)
		}
	}

	orig := editor.NewBuffer(text)
	buf := editor.NewBuffer(text)
	if !meta.BinaryFile && !meta.LargeFile {
		if lang := EditorLanguageForText(filepath.Base(cleanAbs), text); lang != nil {
			orig.SetLanguage(lang)
			buf.SetLanguage(lang)
		}
	}

	langID := detectBuiltinLanguageID(cleanAbs)
	if e != nil {
		langID = e.detectLanguageIDForPath(cleanAbs)
	}

	var gen uint64
	if e != nil {
		gen = e.docOpenGen.Add(1)
	}
	canonPreview, _ := canonicalizePathWithAncestors(cleanAbs)

	return &Document{
		AbsPath:          cleanAbs,
		RelPath:          rel,
		URI:              lsp.PathToURI(cleanAbs),
		VirtualURI:       "review-ro://" + cleanAbs,
		LanguageID:       langID,
		LargeFile:        meta.LargeFile,
		BinaryFile:       meta.BinaryFile,
		ExternalReadOnly: true,
		SizeBytes:        meta.SizeBytes,
		diskSize:         diskSize,
		diskModNano:      diskModNano,
		diskSavedVer:     buf.Version(),
		hasDiskSavedVer:  !meta.BinaryFile,
		Original:         orig,
		Buffer:           buf,
		origin: DocumentOrigin{
			Kind:           DocOriginPreview,
			AbsPath:        cleanAbs,
			CanonicalPath:  canonPreview,
			OpenGeneration: gen,
		},
		openGen: gen,
	}, nil
}

// CloseDocument removes absPath from the open document cache and sends
// textDocument/didClose if an LSP client is attached for its language.
func (e *Engine) CloseDocument(absPath string) {
	e.closeDocumentMatching(absPath, 0)
}

// CloseDocumentIfGeneration closes absPath only if the currently cached
// Document matches expectedOpenGen, preventing stale UI tab closes from closing
// a newly opened replacement document at the same path.
func (e *Engine) CloseDocumentIfGeneration(absPath string, expectedOpenGen uint64) bool {
	if expectedOpenGen == 0 {
		return false
	}
	return e.closeDocumentMatching(absPath, expectedOpenGen)
}

func (e *Engine) closeDocumentMatching(absPath string, expectedOpenGen uint64) bool {
	if isEmptyEnginePath(absPath) {
		return false
	}
	var clean string
	if trimmed := strings.TrimSpace(absPath); deps.IsZipURI(trimmed) {
		clean = cleanDocKey(trimmed)
	} else {
		clean = safeCleanEnginePath(absPath)
		if !filepath.IsAbs(clean) {
			if resolved, _, err := e.ResolvePath(absPath); err == nil {
				clean = resolved
			}
		}
	}

	e.mu.Lock()
	doc, ok := e.docs[clean]
	if ok && doc != nil && expectedOpenGen != 0 {
		doc.mu.Lock()
		curGen := doc.origin.OpenGeneration
		doc.mu.Unlock()
		if curGen != expectedOpenGen {
			e.mu.Unlock()
			return false
		}
	}
	if ok {
		delete(e.docs, clean)
		delete(e.compCache, clean)
		if e.activeFile == clean {
			e.activeFile = ""
			e.cursorLine = 0
			e.cursorCol = 0
		}
	}
	e.mu.Unlock()
	if !ok || doc == nil {
		if expectedOpenGen == 0 {
			e.clearPostfixCache(clean)
			e.clearGoIfaceCache(clean)
			e.ifaceGutter.clearPath(clean)
		}
		return false
	}
	e.clearPostfixCache(clean)
	e.clearGoIfaceCache(clean)
	e.ifaceGutter.clearPath(clean)
	e.releaseEditorFiles(doc, "")
	if doc.VirtualURI != "" {
		return true
	}

	doc.mu.Lock()
	client := doc.lspClient
	uri := doc.URI
	doc.lspClient = nil
	doc.lspVersion = 0
	doc.lastSyncedVer = 0
	doc.lspOpenGen = 0
	doc.mu.Unlock()

	if client == nil && doc.smallText() {
		client = e.getLSPForDoc(doc)
	}
	if client != nil && uri != "" && !e.hasDifferentLiveDocOnClient(clean, doc, client) {
		_ = client.DidClose(uri)
	}
	e.maybeScheduleIdleLSPReapInRootWithTags(doc.LanguageID, e.RootDirForPath(doc.AbsPath), e.docLSPBuildTags(doc))
	return true
}

// SetLSPIdleTimeout configures how long an LSP server stays alive after the last
// open document of its language is closed. Zero disables automatic idle shutdown.
func (e *Engine) SetLSPIdleTimeout(d time.Duration) {
	e.lspMu.Lock()
	e.lspIdleTimeout = d
	e.lspMu.Unlock()
}

// SetLSPTaggedIdleTimeout configures how long a build-tag-specific LSP view
// (such as -tags=wireinject) stays alive after no tagged document is focused/dirty.
func (e *Engine) SetLSPTaggedIdleTimeout(d time.Duration) {
	e.lspMu.Lock()
	e.lspTaggedIdleTimeout = d
	e.lspMu.Unlock()
}

// HibernateColdLSPDocs keeps LSP textDocument/didOpen active only for pinned
// (currently visible active/split) tabs, dirty buffers, and up to maxHotClean
// most-recently-visited normal tabs. Background cold clean tabs—and unfocused
// clean build-tag files such as wire.go—receive textDocument/didClose while
// staying open in UI tabs, dramatically cutting gopls steady-state RAM.
func (e *Engine) HibernateColdLSPDocs(pinnedAbs, mruAbs []string, maxHotClean int) int {
	if maxHotClean <= 0 {
		maxHotClean = 8
	}
	pinnedSet := make(map[string]bool, len(pinnedAbs))
	for _, p := range pinnedAbs {
		if clean := cleanDocKey(p); clean != "" && clean != "." {
			pinnedSet[clean] = true
		}
	}

	e.mu.Lock()
	if len(pinnedAbs) > 0 {
		if first := cleanDocKey(pinnedAbs[0]); first != "" && first != "." {
			if _, ok := e.docs[first]; ok {
				e.activeFile = first
			}
		}
	}
	docs := make([]*Document, 0, len(e.docs))
	docByPath := make(map[string]*Document, len(e.docs))
	for abs, d := range e.docs {
		if d != nil {
			docs = append(docs, d)
			docByPath[abs] = d
		}
	}
	e.mu.Unlock()

	hotSet := make(map[string]bool, maxHotClean+len(pinnedSet)+4)
	cleanCount := 0
	for p := range pinnedSet {
		if d := docByPath[p]; d != nil && d.smallText() && d.VirtualURI == "" {
			hotSet[p] = true
			if d.Buffer == nil || !d.Buffer.Modified() {
				cleanCount++
			}
		}
	}
	// Dirty buffers are always kept hot so unsaved diagnostics and completions stay live.
	for _, d := range docs {
		if d.smallText() && d.VirtualURI == "" && d.Buffer != nil && d.Buffer.Modified() {
			hotSet[d.AbsPath] = true
		}
	}
	// Fill remaining hot slots from MRU (most recent first), excluding background clean
	// build-tag files so -tags=wireinject views can be reaped promptly when unfocused.
	for _, p := range mruAbs {
		if cleanCount >= maxHotClean {
			break
		}
		clean := cleanDocKey(p)
		if hotSet[clean] {
			continue
		}
		d := docByPath[clean]
		if d == nil || !d.smallText() || d.VirtualURI != "" {
			continue
		}
		if e.docLSPBuildTags(d) != "" {
			continue
		}
		hotSet[clean] = true
		cleanCount++
	}

	e.lspMu.Lock()
	e.lspHotSet = hotSet
	e.lspMu.Unlock()

	// Ensure pinned docs are awake in their LSP.
	for p := range pinnedSet {
		if d := docByPath[p]; d != nil && d.smallText() && d.VirtualURI == "" {
			e.EnsureLSPForDoc(d)
			e.syncDocToLSP(d)
		}
	}

	// Hibernate any cold doc currently attached to an LSP via textDocument/didClose.
	hibernated := 0
	type reapTarget struct {
		langID    string
		rootDir   string
		buildTags string
	}
	var toReap []reapTarget
	seenReap := map[reapTarget]bool{}

	for _, d := range docs {
		if !d.smallText() || hotSet[d.AbsPath] {
			continue
		}
		d.mu.Lock()
		client := d.lspClient
		uri := d.URI
		if client != nil {
			d.lspClient = nil
			d.lspVersion = 0
		}
		d.mu.Unlock()
		if client != nil && uri != "" {
			_ = client.DidClose(uri)
			hibernated++
			rt := reapTarget{
				langID:    d.LanguageID,
				rootDir:   e.RootDirForPath(d.AbsPath),
				buildTags: e.docLSPBuildTags(d),
			}
			if !seenReap[rt] {
				seenReap[rt] = true
				toReap = append(toReap, rt)
			}
		}
	}
	for _, rt := range toReap {
		e.maybeScheduleIdleLSPReapInRootWithTags(rt.langID, rt.rootDir, rt.buildTags)
	}
	return hibernated
}

// LSPPIDs returns the OS process IDs of all running language server processes
// for serverKey (e.g. "go") owned by this Engine.
func (e *Engine) LSPPIDs(serverKey string) []int {
	serverKey = strings.ToLower(strings.TrimSpace(serverKey))
	if serverKey == "" {
		serverKey = "go"
	}
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	seen := make(map[int]bool)
	var out []int
	for _, ent := range e.lspEntries {
		if ent == nil || ent.serverKey != serverKey || ent.client == nil {
			continue
		}
		if pid := ent.client.PID(); pid > 0 && !seen[pid] {
			seen[pid] = true
			out = append(out, pid)
		}
	}
	return out
}

// HasActiveLSP reports whether any language server entry for serverKey is
// currently running or starting in this Engine.
func (e *Engine) HasActiveLSP(serverKey string) bool {
	serverKey = strings.ToLower(strings.TrimSpace(serverKey))
	if serverKey == "" {
		serverKey = "go"
	}
	e.lspMu.RLock()
	defer e.lspMu.RUnlock()
	for _, ent := range e.lspEntries {
		if ent != nil && ent.serverKey == serverKey && (ent.client != nil || ent.starting) {
			return true
		}
	}
	return false
}

// HibernateLSP cleanly shuts down all running LSP entries for serverKey (e.g. "go")
// without eagerly restarting them, setting their status to "hibernated" so memory is
// reclaimed immediately while the window sits unfocused in the background. Returning
// focus or interacting with a Go document wakes the server seamlessly via filecache.
func (e *Engine) HibernateLSP(serverKey string) int {
	serverKey = strings.ToLower(strings.TrimSpace(serverKey))
	if serverKey == "" {
		serverKey = "go"
	}
	var toClose []*lsp.Client
	anyChanged := false
	e.lspMu.Lock()
	for _, ent := range e.lspEntries {
		if ent == nil || ent.serverKey != serverKey {
			continue
		}
		if ent.idleTimer != nil {
			ent.idleTimer.Stop()
			ent.idleTimer = nil
		}
		entActive := false
		if ent.client != nil {
			toClose = append(toClose, ent.client)
			ent.client = nil
			entActive = true
		}
		if ent.starting {
			ent.starting = false
			entActive = true
		}
		if entActive || (ent.status != "" && ent.status != "idle" && ent.status != "hibernated" && !strings.Contains(ent.status, "not installed")) {
			ent.status = "hibernated"
			ent.gen++
			anyChanged = true
		}
	}
	e.lspMu.Unlock()

	if !anyChanged && len(toClose) == 0 {
		return 0
	}

	e.mu.Lock()
	for _, d := range e.docs {
		if d == nil || e.serverKeyForLang(d.LanguageID) != serverKey {
			continue
		}
		d.mu.Lock()
		d.lspClient = nil
		d.lspVersion = 0
		d.mu.Unlock()
	}
	e.mu.Unlock()

	if len(toClose) > 0 {
		go func(clients []*lsp.Client) {
			for _, c := range clients {
				_ = c.Close()
			}
		}(toClose)
	}
	e.Log("info", "LSP", "后台休眠语言服务器", fmt.Sprintf("已休眠 %d 个 %s 会话以释放内存，切回窗口时将按需恢复", len(toClose), serverKey))
	e.notifyChange()
	return len(toClose)
}

// RestartLSP cleanly shuts down all running LSP entries for serverKey (e.g. "go")
// across all workspace roots and build-tag views, releasing server heap memory,
// and restarts the server on demand for currently focused documents.
func (e *Engine) RestartLSP(serverKey string) {
	serverKey = strings.ToLower(strings.TrimSpace(serverKey))
	if serverKey == "" {
		serverKey = "go"
	}
	var toClose []*lsp.Client
	e.lspMu.Lock()
	for _, ent := range e.lspEntries {
		if ent == nil || ent.serverKey != serverKey {
			continue
		}
		if ent.idleTimer != nil {
			ent.idleTimer.Stop()
			ent.idleTimer = nil
		}
		if ent.client != nil {
			toClose = append(toClose, ent.client)
			ent.client = nil
		}
		ent.starting = false
		ent.status = "idle"
		ent.gen++
	}
	hotSet := e.lspHotSet
	e.lspMu.Unlock()

	e.mu.Lock()
	var wakeDocs []*Document
	activeAbs := e.activeFile
	for abs, d := range e.docs {
		if d == nil || e.serverKeyForLang(d.LanguageID) != serverKey {
			continue
		}
		d.mu.Lock()
		d.lspClient = nil
		d.lspVersion = 0
		d.mu.Unlock()
		delete(e.diags, abs)
		if d.smallText() && d.VirtualURI == "" {
			if abs == activeAbs || (hotSet != nil && hotSet[abs]) {
				wakeDocs = append(wakeDocs, d)
			}
		}
	}
	e.mu.Unlock()

	if len(toClose) > 0 {
		go func(clients []*lsp.Client) {
			for _, c := range clients {
				_ = c.Close()
			}
		}(toClose)
	}
	e.Log("info", "LSP", "已重启语言服务器", fmt.Sprintf("已关闭 %d 个 %s 会话以释放内存", len(toClose), serverKey))
	for _, d := range wakeDocs {
		e.EnsureLSPForDoc(d)
	}
	e.notifyChange()
}

// ActiveLSPDocStats reports how many workspace documents are open vs. currently
// active (didOpen) in LSP vs. hibernated, plus active build-tag LSP views.
func (e *Engine) ActiveLSPDocStats() (totalOpen, activeInLSP, hibernated, taggedViews int) {
	e.mu.RLock()
	docs := make([]*Document, 0, len(e.docs))
	for _, d := range e.docs {
		if d != nil && d.smallText() && d.VirtualURI == "" {
			docs = append(docs, d)
		}
	}
	e.mu.RUnlock()

	for _, d := range docs {
		if e.serverKeyForLang(d.LanguageID) == "" {
			continue
		}
		totalOpen++
		d.mu.Lock()
		attached := d.lspClient != nil
		d.mu.Unlock()
		if attached {
			activeInLSP++
		} else {
			hibernated++
		}
	}

	e.lspMu.RLock()
	for _, ent := range e.lspEntries {
		if ent != nil && ent.buildTags != "" && (ent.client != nil || ent.starting) {
			taggedViews++
		}
	}
	e.lspMu.RUnlock()
	return totalOpen, activeInLSP, hibernated, taggedViews
}

func (e *Engine) openDocsCountForEntry(serverKey, rootDir, buildTags string) int {
	if serverKey == "" {
		return 0
	}
	e.lspMu.RLock()
	hotSet := e.lspHotSet
	e.lspMu.RUnlock()

	e.mu.RLock()
	docs := make([]*Document, 0, len(e.docs))
	for _, d := range e.docs {
		docs = append(docs, d)
	}
	e.mu.RUnlock()

	count := 0
	for _, d := range docs {
		if d != nil && d.smallText() && d.VirtualURI == "" &&
			e.serverKeyForLang(d.LanguageID) == serverKey &&
			sameDirPath(e.RootDirForPath(d.AbsPath), rootDir) &&
			e.docLSPBuildTags(d) == buildTags {
			if hotSet != nil {
				d.mu.Lock()
				attached := d.lspClient != nil
				d.mu.Unlock()
				if !attached && !hotSet[d.AbsPath] && (d.Buffer == nil || !d.Buffer.Modified()) {
					continue
				}
			}
			count++
		}
	}
	return count
}

func (e *Engine) maybeScheduleIdleLSPReapInRootWithTags(langID, rootDir, buildTags string) {
	serverKey := e.serverKeyForLang(langID)
	if serverKey == "" || e.openDocsCountForEntry(serverKey, rootDir, buildTags) > 0 {
		return
	}
	entryKey := e.lspEntryKeyWithTags(rootDir, serverKey, buildTags)
	e.lspMu.Lock()
	timeout := e.lspIdleTimeout
	if buildTags != "" && e.lspTaggedIdleTimeout > 0 {
		timeout = e.lspTaggedIdleTimeout
	}
	ent := e.lspEntries[entryKey]
	if timeout <= 0 || ent == nil || ent.client == nil {
		e.lspMu.Unlock()
		return
	}
	if ent.idleTimer != nil {
		ent.idleTimer.Stop()
	}
	ent.idleTimer = time.AfterFunc(timeout, func() {
		e.reapIdleLSP(entryKey, serverKey, rootDir, buildTags)
	})
	e.lspMu.Unlock()
}

func (e *Engine) reapIdleLSP(entryKey, serverKey, rootDir, buildTags string) {
	if e.openDocsCountForEntry(serverKey, rootDir, buildTags) > 0 {
		return
	}
	e.lspMu.Lock()
	ent := e.lspEntries[entryKey]
	if ent == nil || ent.client == nil {
		e.lspMu.Unlock()
		return
	}
	if ent.idleTimer != nil {
		ent.idleTimer.Stop()
		ent.idleTimer = nil
	}
	client := ent.client
	ent.client = nil
	ent.starting = false
	ent.status = "idle"
	ent.gen++ // the reaped client's late "disconnected" must not override "idle"
	e.lspMu.Unlock()

	_ = client.Close()
	e.notifyChange()
}

// SyncDocument pushes buffer edits to the document's language server if Buffer.Version() changed.
func (e *Engine) SyncDocument(doc *Document) {
	if doc == nil {
		return
	}
	e.syncDocToLSP(doc)
}

// detachDocumentFromLSP clears any attached LSP client state from doc and sends
// textDocument/didClose so the language server drops any stale in-memory overlay
// without closing a newer document opened at the same URI.
func (e *Engine) detachDocumentFromLSP(doc *Document) {
	if doc == nil {
		return
	}
	doc.mu.Lock()
	client := doc.lspClient
	uri := doc.URI
	abs := doc.AbsPath
	doc.lspClient = nil
	doc.lspVersion = 0
	doc.lastSyncedVer = 0
	doc.lspOpenGen = 0
	doc.mu.Unlock()
	if client != nil && uri != "" && !e.hasDifferentLiveDocOnClient(abs, doc, client) {
		_ = client.DidClose(uri)
	}
}

func (e *Engine) isCurrentDoc(doc *Document) bool {
	if e == nil || doc == nil || doc.IsDetached() {
		return false
	}
	e.mu.RLock()
	doc.mu.Lock()
	abs := doc.AbsPath
	doc.mu.Unlock()
	cur := e.docs[abs]
	e.mu.RUnlock()
	return cur == doc
}

// docLSPSyncState classifies whether doc is normally synchronized with LSP,
// a clean on-disk large file safe for read-only disk queries by an existing LSP,
// or an unsynced large/binary file that must never query stale LSP disk state.
func (e *Engine) docLSPSyncState(doc *Document) docSyncState {
	if doc == nil {
		return lspSyncNormal
	}
	meta := doc.Meta()
	if meta.BinaryFile {
		return lspSyncUnsyncedLarge
	}
	if doc.Buffer == nil {
		if meta.LargeFile {
			return lspSyncUnsyncedLarge
		}
		return lspSyncNormal
	}
	curLen := int64(doc.Buffer.Len())
	isLarge := meta.LargeFile || IsLargeFile(curLen)
	if !isLarge {
		return lspSyncNormal
	}
	if doc.Buffer.Modified() || doc.hasLSPClient() || doc.VirtualURI != "" {
		return lspSyncUnsyncedLarge
	}
	diskSize, diskModNano, diskSavedVer, hasDiskSavedVer := doc.diskSyncMeta()
	if hasDiskSavedVer && doc.Buffer.Version() != diskSavedVer {
		return lspSyncUnsyncedLarge
	}
	info, err := os.Stat(doc.AbsPath)
	if err != nil || info.IsDir() {
		return lspSyncUnsyncedLarge
	}
	if diskModNano != 0 {
		if info.Size() == diskSize && info.ModTime().UnixNano() == diskModNano {
			return lspSyncCleanLargeOnDisk
		}
		return lspSyncUnsyncedLarge
	}
	if info.Size() == curLen {
		return lspSyncCleanLargeOnDisk
	}
	return lspSyncUnsyncedLarge
}

func (e *Engine) syncDocToLSP(doc *Document) {
	if doc == nil || doc.VirtualURI != "" || editorOwnsBytes(doc) {
		return
	}
	if e.verifyLiveDocument(doc) != nil {
		return
	}
	meta := doc.Meta()
	if meta.BinaryFile {
		e.detachDocumentFromLSP(doc)
		return
	}
	if doc.Buffer != nil {
		n := int64(doc.Buffer.Len())
		if IsLargeFile(n) {
			doc.SetFileMeta(n, true)
			e.detachDocumentFromLSP(doc)
			return
		}
		if meta.LargeFile {
			// Document shrank back within MaxLSPFileBytes; resume normal LSP sync.
			doc.SetFileMeta(n, false)
		}
	}
	if !doc.smallText() {
		e.detachDocumentFromLSP(doc)
		return
	}
	if doc.Buffer == nil {
		return
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return
	}

	e.mu.RLock()
	doc.mu.Lock()
	if e.docs[doc.AbsPath] != doc || doc.IsDetached() {
		doc.mu.Unlock()
		e.mu.RUnlock()
		return
	}
	snap := doc.Buffer.Snapshot()
	if n := int64(snap.Len()); IsLargeFile(n) {
		doc.SetFileMeta(n, true)
		prevClient := doc.lspClient
		uri := doc.URI
		abs := doc.AbsPath
		doc.lspClient = nil
		doc.lspVersion = 0
		doc.lastSyncedVer = 0
		doc.lspOpenGen = 0
		doc.mu.Unlock()
		e.mu.RUnlock()
		if prevClient != nil && uri != "" && !e.hasDifferentLiveDocOnClient(abs, doc, prevClient) {
			_ = prevClient.DidClose(uri)
		}
		return
	}

	ver := snap.Version()
	if doc.lspClient != client || doc.lspOpenGen != doc.openGen {
		doc.lspVersion = 1
		doc.lastSyncedVer = ver
		doc.lspClient = client
		doc.lspOpenGen = doc.openGen
		uri := doc.URI
		langID := doc.LanguageID
		lspVer := doc.lspVersion
		e.mu.RUnlock()
		defer doc.mu.Unlock()
		_ = client.DidOpen(uri, langID, lspVer, snap.String())
		return
	}
	if ver == doc.lastSyncedVer {
		doc.mu.Unlock()
		e.mu.RUnlock()
		return
	}
	doc.lspVersion++
	doc.lastSyncedVer = ver
	uri := doc.URI
	lspVer := doc.lspVersion
	e.mu.RUnlock()
	defer doc.mu.Unlock()
	_ = client.DidChange(uri, lspVer, snap.String())
}

// EditorDiagnostics converts cached LSP diagnostics for a document into
// MyGo ui/editor.Diagnostic slices ready for State.SetDiagnostics.
func (e *Engine) EditorDiagnostics(doc *Document) []editor.Diagnostic {
	if doc == nil {
		return nil
	}
	e.mu.RLock()
	raw := slices.Clone(e.diags[doc.AbsPath])
	e.mu.RUnlock()

	if len(raw) == 0 {
		return nil
	}
	out := make([]editor.Diagnostic, 0, len(raw))
	for _, d := range raw {
		start := lspPosToOffset(doc.Buffer, d.Range.Start)
		end := lspPosToOffset(doc.Buffer, d.Range.End)
		if end <= start {
			end = min(start+1, doc.Buffer.Len())
		}
		out = append(out, editor.Diagnostic{
			Start:    start,
			End:      end,
			Severity: mapEditorSeverity(d.Severity),
			Message:  d.Message,
			Source:   d.Source,
		})
	}
	return out
}

// Complete queries the document's LSP server for code completion at a byte offset
// and maps the result directly to MyGo editor.Completion items. For Go documents,
// local postfix completion templates (e.g. `.err`, `.if`, `.forr`, `.print`) are
// also matched and merged even if gopls is offline or returns empty.
func (e *Engine) Complete(ctx context.Context, doc *Document, offset int) ([]editor.Completion, error) {
	var postfixSrc []byte
	var postfixCands []gogen.PostfixCandidate
	if doc != nil && doc.Buffer != nil && doc.LanguageID == "go" && doc.smallText() {
		snap := doc.Buffer.Snapshot()
		postfixSrc = []byte(snap.String())
		postfixCands = gogen.MatchPostfix(postfixSrc, offset)
		e.setPostfixCache(doc.AbsPath, snap.Version(), postfixCands)
	}

	client := e.getLSPForDoc(doc)
	if client == nil {
		if len(postfixCands) > 0 {
			return mergePostfixCompletions(nil, postfixSrc, offset, postfixCands), nil
		}
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	items, err := client.Completion(ctx, doc.URI, pos)
	if err != nil {
		if len(postfixCands) > 0 {
			return mergePostfixCompletions(nil, postfixSrc, offset, postfixCands), nil
		}
		return nil, err
	}
	e.mu.Lock()
	e.compCache[doc.AbsPath] = slices.Clone(items)
	e.mu.Unlock()

	out := make([]editor.Completion, 0, len(items)+len(postfixCands))
	for _, it := range items {
		comp := editor.Completion{
			Label:         it.Label,
			Detail:        it.Detail,
			Kind:          mapCompletionKind(it.Kind),
			Documentation: it.DocumentationText(),
			FilterText:    it.FilterText,
		}
		insert := it.InsertText
		if it.TextEdit != nil && it.TextEdit.NewText != "" {
			insert = it.TextEdit.NewText
		}
		if it.InsertTextFormat == 2 && insert != "" {
			if snip, err := editor.ParseSnippet(insert); err == nil {
				comp.Snippet = snip
			} else {
				comp.Insert = insert
			}
		} else if insert != "" {
			comp.Insert = insert
		}
		out = append(out, comp)
	}
	if len(postfixCands) > 0 {
		out = mergePostfixCompletions(out, postfixSrc, offset, postfixCands)
	}
	return out, nil
}

// HoverAtOffset queries the document's LSP server hover at a byte offset for GUI display.
func (e *Engine) HoverAtOffset(ctx context.Context, doc *Document, offset int) (text string, start, end int, err error) {
	if doc == nil || doc.Buffer == nil {
		return "", 0, 0, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", 0, 0, err
		}
	}
	if !e.isCurrentDoc(doc) {
		return "", 0, 0, context.Canceled
	}
	if e.docLSPSyncState(doc) == lspSyncUnsyncedLarge {
		if doc.Meta().BinaryFile {
			return "", 0, 0, fmt.Errorf("LSP hover is unavailable for binary file %s", doc.GetRelPath())
		}
		if IsLargeFile(int64(doc.Buffer.Len())) {
			doc.SetFileMeta(int64(doc.Buffer.Len()), true)
		}
		e.detachDocumentFromLSP(doc)
		return "", 0, 0, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before querying LSP", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return "", 0, 0, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	snap := doc.Buffer.Snapshot()
	pos := offsetToLSPPosSnapshot(snap, offset)
	h, err := client.Hover(ctx, doc.URI, pos)
	if err != nil || h == nil {
		return "", 0, 0, err
	}
	txt := h.Markdown()
	if txt == "" {
		return "", 0, 0, nil
	}
	if h.Range != nil {
		start = lspPosToOffsetSnapshot(snap, h.Range.Start)
		end = lspPosToOffsetSnapshot(snap, h.Range.End)
	} else {
		start, end = offset, min(offset+1, snap.Len())
	}
	return txt, start, end, nil
}

// DefinitionAtOffset queries gopls definition at a byte offset for exact LSP
// consumers (e.g. symbol rename / struct tag sync). It never returns heuristic
// AST fallback candidates.
func (e *Engine) DefinitionAtOffset(ctx context.Context, doc *Document, offset int) ([]LocationInfo, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !e.isCurrentDoc(doc) {
		return nil, context.Canceled
	}
	pos := offsetToLSPPosSnapshot(doc.Buffer.Snapshot(), offset)
	return e.queryDocLocations(ctx, doc, pos.Line+1, pos.Character+1, func(c *lsp.Client, uri string, pos lsp.Position) ([]lsp.Location, error) {
		return c.Definition(ctx, uri, pos)
	})
}

// NavigateRawDefinitionAtOffset resolves a raw declaration target for explicit
// navigation UI (Cmd+Click when SmartJumpImpl is off, or context-menu View
// Declaration), supporting sync-aware routing and conservative Go AST fallback.
func (e *Engine) NavigateRawDefinitionAtOffset(ctx context.Context, doc *Document, offset int) (*SmartNavResult, error) {
	return e.navigateDefinitionAtOffset(ctx, doc, offset, false)
}

// ReadDocumentLines returns up to count lines starting at 1-based line
// oneBasedLine for absPath, preferring an open in-memory document snapshot over
// reading from disk so Quick Definition reflects unsaved edits and handles large
// files without loading the entire file into memory.
func (e *Engine) ReadDocumentLines(absPath string, oneBasedLine, count int) []string {
	if count <= 0 || oneBasedLine < 1 {
		return nil
	}
	clean := cleanDocKey(absPath)
	if clean == "" {
		return nil
	}
	if e != nil {
		doc, _ := e.verifyCachedDocForPath(clean)
		if doc != nil && doc.Buffer != nil {
			if doc.Meta().BinaryFile {
				return nil
			}
			snap := doc.Buffer.Snapshot()
			total := snap.LineCount()
			start := oneBasedLine - 1
			if start >= total {
				return nil
			}
			end := min(total, start+count)
			out := make([]string, 0, end-start)
			for i := start; i < end; i++ {
				out = append(out, strings.TrimRight(snap.Line(i), "\r"))
			}
			return out
		}
	}
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() {
		return nil
	}
	f, err := os.Open(clean)
	if err != nil {
		return nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32*1024)
	if probeLen := int(min(info.Size(), int64(binaryProbeBytes))); probeLen > 0 {
		if probe, pErr := br.Peek(probeLen); len(probe) > 0 && (pErr == nil || errors.Is(pErr, io.EOF)) {
			if IsBinaryBytes(probe) {
				return nil
			}
		}
	}
	out := make([]string, 0, count)
	lineNo := 1
	endLine := oneBasedLine + count
	for lineNo < endLine {
		raw, rErr := br.ReadString('\n')
		if len(raw) == 0 && rErr != nil {
			break
		}
		if lineNo >= oneBasedLine {
			line := strings.TrimSuffix(raw, "\n")
			line = strings.TrimSuffix(line, "\r")
			out = append(out, line)
		}
		lineNo++
		if rErr != nil {
			break
		}
	}
	return out
}

// ImplementationsAtOffset queries gopls implementations at a byte offset.
func (e *Engine) ImplementationsAtOffset(ctx context.Context, doc *Document, offset int) ([]LocationInfo, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !e.isCurrentDoc(doc) {
		return nil, context.Canceled
	}
	pos := offsetToLSPPosSnapshot(doc.Buffer.Snapshot(), offset)
	return e.queryDocLocations(ctx, doc, pos.Line+1, pos.Character+1, func(c *lsp.Client, uri string, pos lsp.Position) ([]lsp.Location, error) {
		return c.Implementation(ctx, uri, pos)
	})
}

// ImplementationChoicesAtOffset queries LSP implementations at offset, populates
// single-line code previews, and classifies each target as "interface" (parent
// interface), "test" (test/mock implementation), or "impl" (production impl).
func (e *Engine) ImplementationChoicesAtOffset(ctx context.Context, doc *Document, offset int) (*ImplChoicesResult, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !e.isCurrentDoc(doc) {
		return nil, context.Canceled
	}
	snap := doc.Buffer.Snapshot()
	pos := offsetToLSPPosSnapshot(snap, offset)
	line, col := pos.Line+1, pos.Character+1
	_, _, sym := IdentifierRangeAtSnapshot(snap, offset)

	locs, err := e.queryDocLocations(ctx, doc, line, col, func(c *lsp.Client, uri string, pos lsp.Position) ([]lsp.Location, error) {
		return c.Implementation(ctx, uri, pos)
	})
	if err != nil {
		return nil, err
	}
	res := &ImplChoicesResult{Symbol: sym}
	if len(locs) == 0 {
		return res, nil
	}

	var impls, tests, ifaces []NavChoice
	seen := make(map[string]bool, len(locs))
	fileLines := make(map[string][]string)
	for _, loc := range locs {
		cleanPath := filepath.Clean(loc.Path)
		key := fmt.Sprintf("%s:%d:%d", cleanPath, loc.Line, loc.Col)
		if seen[key] {
			continue
		}
		seen[key] = true
		if strings.TrimSpace(loc.Preview) == "" && loc.Line >= 1 {
			loc.Preview = e.readLinePreviewCached(fileLines, cleanPath, loc.Line-1)
		}
		switch {
		case e.isGoInterfaceLocation(loc.Path, loc.Line):
			ifaces = append(ifaces, NavChoice{Location: loc, Kind: "interface"})
		case isTestOrMockPath(loc.RelPath):
			tests = append(tests, NavChoice{Location: loc, Kind: "test"})
		default:
			impls = append(impls, NavChoice{Location: loc, Kind: "impl"})
		}
	}

	originIsIface := e.isGoInterfaceLocation(doc.AbsPath, line)
	if !originIsIface && len(ifaces) > 0 && len(impls) == 0 && len(tests) == 0 {
		res.IsParentQuery = true
	}

	choices := make([]NavChoice, 0, len(impls)+len(tests)+len(ifaces))
	choices = append(choices, impls...)
	choices = append(choices, tests...)
	choices = append(choices, ifaces...)
	res.Choices = choices
	return res, nil
}

const defaultNavRaceGrace = 600 * time.Millisecond

func navResultHasHit(res *SmartNavResult) bool {
	return res != nil && (res.Direct != nil || len(res.Choices) > 0 || res.IsSelfDeclaration)
}

func navResultIsExactHit(res *SmartNavResult) bool {
	return res != nil && res.Confidence == NavConfidenceExact && (res.Direct != nil || res.IsSelfDeclaration)
}

func (e *Engine) lspStatusForNav(doc *Document) (ready bool, progress string, hasClient bool, starting bool, unavailable bool) {
	if e.navLSPStatusFn != nil {
		ready, progress, hasClient = e.navLSPStatusFn(doc)
		return ready, progress, hasClient, false, false
	}
	hasClient = e.getLSPForDoc(doc) != nil
	ready = e.IsLSPReadyForDoc(doc)
	if hasClient {
		progress = e.LSPProgressForDoc(doc)
	}
	starting = e.isLSPStartingForDoc(doc)
	_, status := e.LSPStatusForDoc(doc)
	if strings.HasPrefix(status, "not installed") || strings.HasPrefix(status, "unavailable:") || e.serverKeyForLang(doc.LanguageID) == "" {
		unavailable = true
	}
	return ready, progress, hasClient, starting, unavailable
}

// SmartDefinitionAtOffset performs Winc/GoLand-style smart navigation:
//   - Respects large-file LSP sync state (never querying stale disk copies for unsaved >2 MiB docs).
//   - Falls back conservatively to snapshot-based Go AST navigation while LSP is starting/indexing,
//     on large files, or when Phase 1 Definition exceeds the 600ms grace window.
//   - For Go interface types or interface methods: queries implementations without AST preemption,
//     prioritizes production implementations over *_test.go / mocks, and jumps straight to the
//     implementation when unambiguous (or returns Choices when multiple exist).
func (e *Engine) SmartDefinitionAtOffset(ctx context.Context, doc *Document, offset int) (*SmartNavResult, error) {
	return e.navigateDefinitionAtOffset(ctx, doc, offset, true)
}

func (e *Engine) navigateDefinitionAtOffset(ctx context.Context, doc *Document, offset int, smartImpl bool) (*SmartNavResult, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, errors.New("document is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !e.isCurrentDoc(doc) {
		return nil, context.Canceled
	}

	snap := doc.Buffer.Snapshot()
	docVer := snap.Version()
	pos := offsetToLSPPosSnapshot(snap, offset)
	line, col := pos.Line+1, pos.Character+1
	identStart, identEnd, sym := IdentifierRangeAtSnapshot(snap, offset)
	var identStartCol, identEndCol int
	if identEnd > identStart {
		sp := snap.Pos(identStart)
		ep := snap.Pos(identEnd)
		if sp.Line == pos.Line && ep.Line == pos.Line {
			identStartCol = sp.Col + 1
			identEndCol = ep.Col
		}
	}

	// If an edit pushed this document above MaxLSPFileBytes before the debounced
	// sync ran, update metadata and detach any stale LSP overlay right away.
	if n := int64(snap.Len()); IsLargeFile(n) {
		if !doc.IsLargeFile() {
			doc.SetFileMeta(n, true)
		}
		if doc.hasLSPClient() {
			e.detachDocumentFromLSP(doc)
		}
	}

	defQueryFn := e.navDefQueryFn
	if defQueryFn == nil {
		defQueryFn = func(qCtx context.Context, d *Document, l, c int) ([]LocationInfo, error) {
			return e.queryDocLocations(qCtx, d, l, c, func(client *lsp.Client, uri string, p lsp.Position) ([]lsp.Location, error) {
				return client.Definition(qCtx, uri, p)
			})
		}
	}
	implQueryFn := e.navImplQueryFn
	if implQueryFn == nil {
		implQueryFn = func(qCtx context.Context, d *Document, l, c int) ([]LocationInfo, error) {
			return e.queryDocLocations(qCtx, d, l, c, func(client *lsp.Client, uri string, p lsp.Position) ([]lsp.Location, error) {
				return client.Implementation(qCtx, uri, p)
			})
		}
	}
	astQueryFn := e.navASTFn
	if astQueryFn == nil {
		astQueryFn = e.astNavigateAtOffset
	}
	grace := e.navRaceGrace
	if grace <= 0 {
		grace = defaultNavRaceGrace
	}

	runAST := func(astCtx context.Context, reason string) *SmartNavResult {
		if doc.LanguageID != "go" || astCtx.Err() != nil {
			return nil
		}
		raw := astQueryFn(astCtx, doc, snap, docVer, offset, reason)
		if raw == nil {
			return &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: reason}
		}
		res := *raw
		if res.Symbol == "" {
			res.Symbol = sym
		}
		if res.Source == "" {
			res.Source = NavSourceAST
		}
		if res.FallbackReason == "" {
			res.FallbackReason = reason
		}
		return &res
	}

	syncState := e.docLSPSyncState(doc)
	switch syncState {
	case lspSyncUnsyncedLarge:
		res := runAST(ctx, "unsaved_large_file")
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if res == nil {
			res = &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: "unsaved_large_file"}
		}
		if !navResultHasHit(res) && res.StopReason == "" {
			res.StopReason = "未在未保存的大文件中定位到符号定义（大文件未同步至 LSP）"
		}
		return res, nil

	case lspSyncCleanLargeOnDisk:
		ready, progress, hasClient, _, _ := e.lspStatusForNav(doc)
		if !hasClient {
			res := runAST(ctx, "large_file")
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if res == nil {
				res = &SmartNavResult{Symbol: sym, Source: NavSourceAST, FallbackReason: "large_file"}
			}
			if !navResultHasHit(res) && res.StopReason == "" {
				res.StopReason = "大文件已关闭 LSP，且本地快速解析未定位到该符号定义"
			}
			return res, nil
		}
		if doc.LanguageID == "go" && (!ready || progress != "") {
			astRes := runAST(ctx, "large_file")
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if navResultIsExactHit(astRes) || (astRes != nil && len(astRes.Choices) > 0) {
				return astRes, nil
			}
			return e.runLSPNavWithRace(ctx, doc, line, col, identStartCol, identEndCol, sym, smartImpl, false, true, astRes, grace, "large_file", "large_file", defQueryFn, implQueryFn, runAST)
		}
		return e.runLSPNavWithRace(ctx, doc, line, col, identStartCol, identEndCol, sym, smartImpl, doc.LanguageID == "go", false, nil, grace, "lsp_slow", "large_file", defQueryFn, implQueryFn, runAST)
	}

	// lspSyncNormal
	ready, progress, hasClient, starting, unavailable := e.lspStatusForNav(doc)
	astTried := false
	var priorAST *SmartNavResult
	if doc.LanguageID == "go" && (!ready || progress != "") {
		if e.navLSPStatusFn == nil {
			e.EnsureLSPForDoc(doc)
			ready, progress, hasClient, starting, unavailable = e.lspStatusForNav(doc)
		}
		reason := "lsp_unavailable"
		if progress != "" {
			reason = "indexing"
		} else if starting || hasClient || (e.navLSPStatusFn != nil && e.navDefQueryFn != nil) {
			reason = "starting"
		}
		astRes := runAST(ctx, reason)
		astTried = true
		priorAST = astRes
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if navResultIsExactHit(astRes) || (astRes != nil && len(astRes.Choices) > 0) {
			return astRes, nil
		}
		if e.navDefQueryFn == nil && (unavailable || (!hasClient && !starting)) {
			return nil, e.lspNotReadyError(doc)
		}
	}

	enableGraceRace := doc.LanguageID == "go" && !astTried
	return e.runLSPNavWithRace(ctx, doc, line, col, identStartCol, identEndCol, sym, smartImpl, enableGraceRace, astTried, priorAST, grace, "lsp_slow", "", defQueryFn, implQueryFn, runAST)
}

func (e *Engine) runLSPNavWithRace(
	ctx context.Context,
	doc *Document,
	line, col int,
	identStartCol, identEndCol int,
	sym string,
	smartImpl bool,
	enableGraceRace bool,
	astAlreadyTried bool,
	priorAST *SmartNavResult,
	grace time.Duration,
	raceReason string,
	emptyReason string,
	defQueryFn func(ctx context.Context, doc *Document, line, col int) ([]LocationInfo, error),
	implQueryFn func(ctx context.Context, doc *Document, line, col int) ([]LocationInfo, error),
	runAST func(astCtx context.Context, reason string) *SmartNavResult,
) (*SmartNavResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	emitNavPhase(ctx, NavPhaseDefinition)

	defCtx, cancelDef := context.WithCancel(ctx)
	defer cancelDef()

	type defOutcome struct {
		defs []LocationInfo
		err  error
	}
	defCh := make(chan defOutcome, 1)
	go func() {
		defs, err := defQueryFn(defCtx, doc, line, col)
		defCh <- defOutcome{defs: defs, err: err}
	}()

	var outcome defOutcome
	backupAST := priorAST

	if !enableGraceRace {
		select {
		case <-ctx.Done():
			cancelDef()
			return nil, ctx.Err()
		case outcome = <-defCh:
		}
	} else {
		timer := time.NewTimer(grace)
		defer timer.Stop()

		select {
		case <-ctx.Done():
			cancelDef()
			return nil, ctx.Err()
		case outcome = <-defCh:
			timer.Stop()
		case <-timer.C:
			if err := ctx.Err(); err != nil {
				cancelDef()
				return nil, err
			}
			// Grace window elapsed while Phase 1 Definition is still pending:
			// run backup Go AST concurrently WITHOUT canceling defCtx yet.
			emitNavPhase(ctx, NavPhaseASTFallback)
			astCtx, cancelAST := context.WithCancel(ctx)
			astCh := make(chan *SmartNavResult, 1)
			go func() {
				astCh <- runAST(astCtx, raceReason)
			}()

			select {
			case <-ctx.Done():
				cancelDef()
				cancelAST()
				return nil, ctx.Err()
			case outcome = <-defCh:
				cancelAST()
			case astRes := <-astCh:
				cancelAST()
				if err := ctx.Err(); err != nil {
					cancelDef()
					return nil, err
				}
				if navResultIsExactHit(astRes) {
					out := *astRes
					out.FallbackReason = raceReason
					cancelDef()
					return &out, nil
				}
				// Candidate or empty AST never preempts LSP; restore Definition
				// phase so the UI reflects that we are back waiting on LSP.
				backupAST = astRes
				emitNavPhase(ctx, NavPhaseDefinition)
				select {
				case <-ctx.Done():
					cancelDef()
					return nil, ctx.Err()
				case outcome = <-defCh:
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errors.Is(outcome.err, context.Canceled) {
		return nil, context.Canceled
	}

	if outcome.err != nil || len(outcome.defs) == 0 {
		if backupAST == nil && !astAlreadyTried && doc.LanguageID == "go" {
			fbReason := emptyReason
			if fbReason == "" {
				if outcome.err != nil {
					fbReason = "lsp_unavailable"
				} else {
					fbReason = "lsp_empty"
				}
			}
			backupAST = runAST(ctx, fbReason)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if navResultHasHit(backupAST) {
			return backupAST, nil
		}
		if outcome.err != nil {
			return nil, outcome.err
		}
		emptyRes := &SmartNavResult{Symbol: sym, Source: NavSourceLSP}
		if backupAST != nil && backupAST.StopReason != "" {
			emptyRes.StopReason = backupAST.StopReason
			emptyRes.FallbackReason = backupAST.FallbackReason
		} else if emptyReason == "large_file" {
			emptyRes.FallbackReason = "large_file"
			emptyRes.StopReason = "LSP 与本地快速解析均未在大文件中定位到该符号定义"
		}
		return emptyRes, nil
	}

	def := outcome.defs[0]
	isSelfDef := filepath.Clean(def.Path) == filepath.Clean(doc.AbsPath) &&
		def.Line == line &&
		(def.Col <= 0 || identStartCol <= 0 || (def.Col >= identStartCol && def.Col <= identEndCol))
	if !smartImpl || doc.LanguageID != "go" || !e.isGoInterfaceLocation(def.Path, def.Line) {
		return &SmartNavResult{
			Symbol:            sym,
			Direct:            &def,
			IsSelfDeclaration: isSelfDef,
			Source:            NavSourceLSP,
			Confidence:        NavConfidenceExact,
		}, nil
	}

	// Phase 2: Go interface implementations lookup — strictly protected against AST preemption.
	emitNavPhase(ctx, NavPhaseImplementations)
	impls, implErr := implQueryFn(ctx, doc, line, col)
	if errors.Is(implErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return nil, context.Canceled
	}
	if implErr != nil || len(impls) == 0 {
		return &SmartNavResult{
			Symbol:            sym,
			Direct:            &def,
			IsSelfDeclaration: isSelfDef,
			Source:            NavSourceLSP,
			Confidence:        NavConfidenceExact,
		}, nil
	}

	var prodImpls []LocationInfo
	var testImpls []LocationInfo
	seen := make(map[string]bool)
	defKey := fmt.Sprintf("%s:%d", filepath.Clean(def.Path), def.Line)
	seen[defKey] = true

	for _, loc := range impls {
		key := fmt.Sprintf("%s:%d", filepath.Clean(loc.Path), loc.Line)
		if seen[key] {
			continue
		}
		seen[key] = true
		// Skip other interface declarations (e.g. embedded super-interfaces).
		if e.isGoInterfaceLocation(loc.Path, loc.Line) {
			continue
		}
		if isTestOrMockPath(loc.RelPath) {
			testImpls = append(testImpls, loc)
		} else {
			prodImpls = append(prodImpls, loc)
		}
	}

	// Single unambiguous production implementation -> jump directly!
	if len(prodImpls) == 1 {
		target := prodImpls[0]
		return &SmartNavResult{
			Symbol:         sym,
			Direct:         &target,
			ResolvedToImpl: true,
			Source:         NavSourceLSP,
			Confidence:     NavConfidenceExact,
		}, nil
	}
	// No production impls, single test impl -> jump directly!
	if len(prodImpls) == 0 && len(testImpls) == 1 {
		target := testImpls[0]
		return &SmartNavResult{
			Symbol:         sym,
			Direct:         &target,
			ResolvedToImpl: true,
			Source:         NavSourceLSP,
			Confidence:     NavConfidenceExact,
		}, nil
	}
	// No concrete implementations found -> fall back to interface definition.
	if len(prodImpls) == 0 && len(testImpls) == 0 {
		return &SmartNavResult{
			Symbol:            sym,
			Direct:            &def,
			IsSelfDeclaration: isSelfDef,
			Source:            NavSourceLSP,
			Confidence:        NavConfidenceExact,
		}, nil
	}

	// Multiple implementations -> return ordered choices for picker UI.
	choices := make([]NavChoice, 0, len(prodImpls)+len(testImpls)+1)
	for _, loc := range prodImpls {
		choices = append(choices, NavChoice{Location: loc, Kind: "impl"})
	}
	for _, loc := range testImpls {
		choices = append(choices, NavChoice{Location: loc, Kind: "test"})
	}
	choices = append(choices, NavChoice{Location: def, Kind: "interface"})
	return &SmartNavResult{
		Symbol:         sym,
		Choices:        choices,
		ResolvedToImpl: true,
		Source:         NavSourceLSP,
		Confidence:     NavConfidenceExact,
	}, nil
}

const maxGoIfaceCacheEntries = 64

type goIfaceCacheEntry struct {
	fromOpenDoc bool
	docVer      uint64
	modNano     int64
	size        int64
	lastUsed    uint64
	ranges      [][2]int // sorted, disjoint inclusive 1-based [startLine, endLine] interface line ranges
}

func (e *Engine) clearGoIfaceCache(cleanAbs string) {
	e.goIfaceCacheMu.Lock()
	delete(e.goIfaceCache, cleanAbs)
	e.goIfaceCacheMu.Unlock()
}

func (e *Engine) storeGoIfaceCache(cleanAbs string, entry goIfaceCacheEntry) {
	e.goIfaceCacheMu.Lock()
	if e.goIfaceCache == nil {
		e.goIfaceCache = make(map[string]goIfaceCacheEntry)
	}
	if _, exists := e.goIfaceCache[cleanAbs]; !exists && len(e.goIfaceCache) >= maxGoIfaceCacheEntries {
		var oldestKey string
		var oldestSeq uint64
		first := true
		for k, v := range e.goIfaceCache {
			if first || v.lastUsed < oldestSeq {
				oldestKey = k
				oldestSeq = v.lastUsed
				first = false
			}
		}
		if !first {
			delete(e.goIfaceCache, oldestKey)
		}
	}
	e.goIfaceCacheSeq++
	entry.lastUsed = e.goIfaceCacheSeq
	e.goIfaceCache[cleanAbs] = entry
	e.goIfaceCacheMu.Unlock()
}

func (e *Engine) isGoInterfaceLocation(absPath string, oneBasedLine int) bool {
	if strings.ToLower(filepath.Ext(absPath)) != ".go" || oneBasedLine < 1 {
		return false
	}
	cleanAbs := filepath.Clean(absPath)

	doc, ok := e.verifyCachedDocForPath(cleanAbs)
	if ok && doc != nil && doc.Buffer != nil {
		snap := doc.Buffer.Snapshot()
		ver := snap.Version()
		e.goIfaceCacheMu.Lock()
		if ent, hit := e.goIfaceCache[cleanAbs]; hit && ent.fromOpenDoc && ent.docVer == ver {
			e.goIfaceCacheSeq++
			ent.lastUsed = e.goIfaceCacheSeq
			e.goIfaceCache[cleanAbs] = ent
			ranges := ent.ranges
			e.goIfaceCacheMu.Unlock()
			return lineInRanges(ranges, oneBasedLine)
		}
		e.goIfaceCacheMu.Unlock()

		e.goIfaceParseCount.Add(1)
		ranges := collectGoInterfaceLineRanges(snap.String())
		e.storeGoIfaceCache(cleanAbs, goIfaceCacheEntry{
			fromOpenDoc: true,
			docVer:      ver,
			ranges:      ranges,
		})
		return lineInRanges(ranges, oneBasedLine)
	}

	info, err := os.Stat(cleanAbs)
	if err != nil || info.IsDir() {
		return false
	}
	modNano := info.ModTime().UnixNano()
	size := info.Size()

	e.goIfaceCacheMu.Lock()
	if ent, hit := e.goIfaceCache[cleanAbs]; hit && !ent.fromOpenDoc && ent.modNano == modNano && ent.size == size {
		e.goIfaceCacheSeq++
		ent.lastUsed = e.goIfaceCacheSeq
		e.goIfaceCache[cleanAbs] = ent
		ranges := ent.ranges
		e.goIfaceCacheMu.Unlock()
		return lineInRanges(ranges, oneBasedLine)
	}
	e.goIfaceCacheMu.Unlock()

	data, err := os.ReadFile(cleanAbs)
	if err != nil {
		return false
	}
	e.goIfaceParseCount.Add(1)
	ranges := collectGoInterfaceLineRanges(string(data))
	e.storeGoIfaceCache(cleanAbs, goIfaceCacheEntry{
		fromOpenDoc: false,
		modNano:     modNano,
		size:        size,
		ranges:      ranges,
	})
	return lineInRanges(ranges, oneBasedLine)
}

func isGoInterfaceSourceLine(src string, oneBasedLine int) bool {
	if oneBasedLine < 1 || strings.TrimSpace(src) == "" {
		return false
	}
	return lineInRanges(collectGoInterfaceLineRanges(src), oneBasedLine)
}

func collectGoInterfaceLineRanges(src string) [][2]int {
	if strings.TrimSpace(src) == "" {
		return nil
	}
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if file == nil {
		return nil
	}
	var ranges [][2]int
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Type == nil {
			return true
		}
		typ := ts.Type
		for {
			p, ok := typ.(*ast.ParenExpr)
			if !ok {
				break
			}
			typ = p.X
		}
		iface, ok := typ.(*ast.InterfaceType)
		if !ok {
			return true
		}
		// Match the interface declaration header (handles single-line,
		// grouped `type (...)`, generic `type Repo[T any] interface { ... }`,
		// and multi-line type parameter lists).
		if ts.Name != nil && ts.Name.Pos().IsValid() && iface.Interface.IsValid() {
			nameLine := fset.Position(ts.Name.Pos()).Line
			ifaceLine := fset.Position(iface.Interface).Line
			if nameLine > 0 && ifaceLine >= nameLine {
				ranges = append(ranges, [2]int{nameLine, ifaceLine})
			}
		} else if iface.Interface.IsValid() {
			ifaceLine := fset.Position(iface.Interface).Line
			if ifaceLine > 0 {
				ranges = append(ranges, [2]int{ifaceLine, ifaceLine})
			}
		}
		// Match interface method declarations and embedded interfaces.
		if iface.Methods != nil {
			for _, field := range iface.Methods.List {
				if field == nil || !field.Pos().IsValid() {
					continue
				}
				startLine := fset.Position(field.Pos()).Line
				endLine := startLine
				if field.End().IsValid() {
					endLine = fset.Position(field.End()).Line
				}
				if startLine > 0 && endLine >= startLine {
					ranges = append(ranges, [2]int{startLine, endLine})
				}
			}
		}
		return false
	})
	return mergeLineRanges(ranges)
}

func mergeLineRanges(ranges [][2]int) [][2]int {
	if len(ranges) <= 1 {
		return ranges
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i][0] != ranges[j][0] {
			return ranges[i][0] < ranges[j][0]
		}
		return ranges[i][1] < ranges[j][1]
	})
	out := ranges[:1]
	for _, r := range ranges[1:] {
		last := &out[len(out)-1]
		if r[0] <= last[1]+1 {
			if r[1] > last[1] {
				last[1] = r[1]
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}

func lineInRanges(ranges [][2]int, line int) bool {
	if line < 1 || len(ranges) == 0 {
		return false
	}
	idx := sort.Search(len(ranges), func(i int) bool {
		return ranges[i][1] >= line
	})
	return idx < len(ranges) && ranges[idx][0] <= line
}

func isTestOrMockPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	base := filepath.Base(lower)
	if strings.HasSuffix(base, "_test.go") {
		return true
	}
	if strings.Contains(lower, "/mock/") || strings.Contains(lower, "/mocks/") ||
		strings.HasPrefix(base, "mock_") || strings.HasSuffix(base, "_mock.go") ||
		strings.HasPrefix(base, "fake_") || strings.HasSuffix(base, "_fake.go") {
		return true
	}
	return false
}

// BreakpointsForFile returns breakpoints for a given absolute file path.
func (e *Engine) BreakpointsForFile(absPath string) []Breakpoint {
	absPath = filepath.Clean(absPath)
	e.mu.RLock()
	defer e.mu.RUnlock()
	m := e.breakpoints[absPath]
	if len(m) == 0 {
		return nil
	}
	out := make([]Breakpoint, 0, len(m))
	for _, bp := range m {
		bp.Enabled = cloneBoolPtr(bp.Enabled)
		out = append(out, bp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

// DiagnosticCounts returns total (errors, warnings) across the workspace.
func (e *Engine) DiagnosticCounts() (errs, warns int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, list := range e.diags {
		for _, d := range list {
			switch d.Severity {
			case lsp.SeverityError:
				errs++
			case lsp.SeverityWarning:
				warns++
			}
		}
	}
	return errs, warns
}

// --- engine.Service implementation ---

const maxWorkspaceWalkEntries = 30000

func shouldSkipWorkspaceDir(rootDir, name string) bool {
	if name == ".git" || name == "node_modules" || name == ".codegraph" || name == ".next" || name == ".venv" || name == "__pycache__" {
		return true
	}
	home, _ := os.UserHomeDir()
	cleanRoot := filepath.Clean(rootDir)
	isBroadRoot := filepath.Dir(cleanRoot) == cleanRoot || (home != "" && cleanRoot == filepath.Clean(home))
	if isBroadRoot {
		switch name {
		case "System", "Volumes", "Library", "Applications", "private", "dev", "proc", "sys", ".Trash", "Pictures", "Movies", "Music":
			return true
		}
	}
	return false
}

func (e *Engine) ListFiles(_ context.Context, pattern string) ([]FileEntry, error) {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	var entries []FileEntry

	type docSnap struct {
		abs    string
		doc    *Document
		origin DocumentOrigin
		ver    uint64
	}
	e.mu.RLock()
	rawDocs := make([]docSnap, 0, len(e.docs))
	for k, v := range e.docs {
		if v == nil {
			continue
		}
		v.mu.Lock()
		orig := v.origin
		v.mu.Unlock()
		var ver uint64
		if v.Buffer != nil {
			ver = v.Buffer.Version()
		}
		rawDocs = append(rawDocs, docSnap{abs: k, doc: v, origin: orig, ver: ver})
	}
	diags := make(map[string][]lsp.Diagnostic, len(e.diags))
	for k, v := range e.diags {
		diags[k] = v
	}
	e.mu.RUnlock()

	docs := make(map[string]*Document, len(rawDocs))
	for _, ds := range rawDocs {
		if ds.doc.IsDetached() || e.verifyDocumentOrigin(ds.origin, ds.abs) != nil {
			e.evictDriftedDocument(ds.abs, ds.doc, ds.origin, ds.ver)
			delete(diags, ds.abs)
			continue
		}
		docs[ds.abs] = ds.doc
	}

	roots := e.WorkspaceRoots()
	multi := len(roots) > 1
	for _, r := range roots {
		if len(entries) >= maxWorkspaceWalkEntries {
			break
		}
		err := filepath.WalkDir(r.Dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if len(entries) >= maxWorkspaceWalkEntries {
				return filepath.SkipAll
			}
			name := d.Name()
			if d.IsDir() {
				if path != r.Dir && shouldSkipWorkspaceDir(r.Dir, name) {
					return filepath.SkipDir
				}
				return nil
			}
			if name == ".DS_Store" {
				return nil
			}
			if isIgnoredBinaryExt(filepath.Ext(name)) {
				return nil
			}
			rel, err := filepath.Rel(r.Dir, path)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if multi {
				relSlash = r.Name + "/" + relSlash
			}
			if pattern != "" && !strings.Contains(strings.ToLower(relSlash), pattern) {
				return nil
			}
			cleanAbs := filepath.Clean(path)
			entry := FileEntry{
				RelPath: relSlash,
				AbsPath: cleanAbs,
			}
			if doc, ok := docs[cleanAbs]; ok && !doc.ExternalReadOnly {
				entry.Modified = doc.Buffer.Modified()
			}
			for _, dg := range diags[cleanAbs] {
				if dg.Severity == lsp.SeverityError {
					entry.Errors++
				} else if dg.Severity == lsp.SeverityWarning {
					entry.Warnings++
				}
			}
			entries = append(entries, entry)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelPath < entries[j].RelPath })
	return entries, nil
}

func (e *Engine) ActiveContext(ctx context.Context) (*ActiveContext, error) {
	bps, _ := e.ListBreakpoints(ctx)
	type docSnap struct {
		abs    string
		doc    *Document
		origin DocumentOrigin
		ver    uint64
	}
	e.mu.RLock()
	rawDocs := make([]docSnap, 0, len(e.docs))
	for abs, d := range e.docs {
		if d == nil {
			continue
		}
		d.mu.Lock()
		orig := d.origin
		d.mu.Unlock()
		var ver uint64
		if d.Buffer != nil {
			ver = d.Buffer.Version()
		}
		rawDocs = append(rawDocs, docSnap{abs: abs, doc: d, origin: orig, ver: ver})
	}
	activeFile := e.activeFile
	line, col := e.cursorLine, e.cursorCol
	e.mu.RUnlock()

	validDocs := make(map[string]*Document, len(rawDocs))
	openFiles := make([]string, 0, len(rawDocs))
	evictedActive := false
	for _, ds := range rawDocs {
		if ds.doc.IsDetached() || e.verifyDocumentOrigin(ds.origin, ds.abs) != nil {
			e.evictDriftedDocument(ds.abs, ds.doc, ds.origin, ds.ver)
			if ds.abs == activeFile {
				evictedActive = true
			}
			continue
		}
		validDocs[ds.abs] = ds.doc
		openFiles = append(openFiles, ds.doc.GetRelPath())
	}
	sort.Strings(openFiles)

	activeRel := ""
	if activeFile != "" && !evictedActive {
		if d, ok := validDocs[activeFile]; ok && d != nil {
			if rel := d.GetRelPath(); rel != "" {
				activeRel = rel
			} else {
				activeRel = e.VirtualRelPath(activeFile)
			}
		} else if archive, inner, ok := deps.ParseZipURI(activeFile); ok && inner != "" {
			activeRel = zipDisplayRelPath(archive, inner)
		} else {
			activeRel = e.VirtualRelPath(activeFile)
		}
	}
	if evictedActive {
		line, col = 0, 0
	}

	roots := e.WorkspaceRoots()
	return &ActiveContext{
		RootDir:     e.rootDir,
		Roots:       roots,
		MultiRoot:   len(roots) > 1,
		ActiveFile:  activeRel,
		CursorLine:  line,
		CursorCol:   col,
		OpenFiles:   openFiles,
		LSPStatus:   e.LSPStatus(),
		Breakpoints: bps,
		Mode:        e.mode,
	}, nil
}

func (e *Engine) OpenFile(_ context.Context, path string, line, col int) (*ReadResult, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	res, err := e.readDocumentVerified(doc, 0, 0)
	if err != nil {
		return nil, err
	}
	if line < 1 {
		line = 1
	}
	if col < 1 {
		col = 1
	}
	e.SetActiveCursor(doc.AbsPath, line, col)
	e.notifyNavigate(doc.AbsPath, line, col)
	e.notifyChange()
	return res, nil
}

func (e *Engine) ReadFile(_ context.Context, path string, startLine, endLine int) (*ReadResult, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	return e.readDocumentVerified(doc, startLine, endLine)
}

func (e *Engine) readDocumentVerified(doc *Document, startLine, endLine int) (*ReadResult, error) {
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, err
	}
	res := e.readDocument(doc, startLine, endLine)
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, err
	}
	return res, nil
}

func (e *Engine) readDocument(doc *Document, startLine, endLine int) *ReadResult {
	doc.mu.Lock()
	owned := e.EditorFileOwned(doc.AbsPath)
	buf := doc.Buffer
	if owned {
		buf = doc.Original
	}
	snapshot := buf.Snapshot()
	meta := doc.Meta()
	result := &ReadResult{
		EditorSnapshot:   owned,
		Path:             doc.AbsPath,
		RelPath:          doc.RelPath,
		LineCount:        snapshot.LineCount(),
		Modified:         buf.Modified(),
		Version:          snapshot.Version(),
		LargeFile:        meta.LargeFile,
		BinaryFile:       meta.BinaryFile,
		SizeBytes:        meta.SizeBytes,
		ExternalReadOnly: doc.ExternalReadOnly,
		VirtualURI:       doc.VirtualURI,
	}
	doc.mu.Unlock()
	total := result.LineCount
	if startLine > 0 || endLine > 0 {
		if startLine < 1 {
			startLine = 1
		}
		if endLine < 1 || endLine > total {
			endLine = total
		}
		if startLine <= endLine {
			lines := make([]string, 0, endLine-startLine+1)
			for i := startLine - 1; i < endLine && i < total; i++ {
				lines = append(lines, snapshot.Line(i))
			}
			result.Content = strings.Join(lines, "\n")
		}
	} else {
		result.Content = snapshot.String()
	}
	return result
}

func (e *Engine) EditFile(ctx context.Context, req EditRequest) (*EditResult, error) {
	if e.IsExternalPath(req.Path) {
		return nil, ErrReadOnlyExternal
	}
	if err := e.CheckWorkspaceFileWrite(req.Path); err != nil {
		return nil, err
	}
	doc, err := e.GetOrOpenDocument(req.Path)
	if err != nil {
		return nil, err
	}
	if doc.ExternalReadOnly {
		return nil, ErrReadOnlyExternal
	}
	release, err := e.reserveSourceWrite(doc.AbsPath)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, err
	}
	if doc.Meta().BinaryFile {
		return nil, fmt.Errorf("cannot edit binary file %s", doc.GetRelPath())
	}

	edit := editor.Edit{End: doc.Buffer.Len(), Text: req.NewText}
	if !req.FullFile {
		if req.OldText == "" {
			return nil, errors.New("old_text is required unless full_file is true")
		}
		cur := doc.Buffer.String()
		idx := strings.Index(cur, req.OldText)
		if idx < 0 {
			return nil, fmt.Errorf("old_text not found in %s", doc.GetRelPath())
		}
		edit.Start, edit.End = idx, idx+len(req.OldText)
	}
	cp, err := e.captureAgentEdits(ctx, doc.AbsPath)
	if err != nil {
		return nil, err
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, err
	}
	doc.Buffer.EditRemote(edit)
	e.syncDocToLSP(doc)
	e.markTurnEdit(doc.AbsPath, cp)
	saved := false
	if req.Save {
		if err := e.saveDocumentInTurn(doc, cp); err != nil {
			return nil, err
		}
		saved = true
	}
	e.notifyChange()
	return &EditResult{
		Path:     doc.AbsPath,
		RelPath:  doc.GetRelPath(),
		Modified: doc.Buffer.Modified(),
		Saved:    saved,
		Version:  doc.Buffer.Version(),
	}, nil
}

func (e *Engine) SaveFile(ctx context.Context, path string) error {
	if e.IsExternalPath(path) {
		return ErrReadOnlyExternal
	}
	abs, _, err := e.ResolvePath(path)
	if err != nil {
		return err
	}
	// Check cached document BEFORE CheckWorkspaceFileWrite (which evicts drifted
	// docs) so a drifted dirty document is quarantined into detachedDocs and
	// SaveFile reports an explicit conflict rather than silently saving the new repo.
	e.mu.RLock()
	cached := e.docs[abs]
	var cachedOrig DocumentOrigin
	var cachedVer uint64
	if cached != nil {
		cached.mu.Lock()
		cachedOrig = cached.origin
		cached.mu.Unlock()
		if cached.Buffer != nil {
			cachedVer = cached.Buffer.Version()
		}
	}
	e.mu.RUnlock()
	if cached != nil {
		if cached.IsDetached() || e.verifyDocumentOrigin(cachedOrig, abs) != nil {
			_, wasDirty := e.evictDriftedDocument(abs, cached, cachedOrig, cachedVer)
			if wasDirty {
				return fmt.Errorf("%w: unsaved document %s was detached because its workspace root changed", ErrDocumentOriginDrifted, cached.GetRelPath())
			}
		}
	}

	if err := e.CheckWorkspaceFileWrite(path); err != nil {
		return err
	}

	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return err
	}
	if doc.ExternalReadOnly {
		return ErrReadOnlyExternal
	}
	cp, err := e.reserveCheckpointPaths(ctx, doc.AbsPath)
	if err != nil {
		return err
	}
	if err := e.saveDocumentInTurn(doc, cp); err != nil {
		return err
	}
	e.notifyChange()
	return nil
}

// SaveFileWithOrigin saves path only if the currently open document matches
// expected's OpenGeneration and physical RootIdentity. If the document was
// evicted, replaced by a newer open generation, or its root drifted, any stale
// dirty buffer is quarantined into DetachedDirtyDocuments and an explicit
// ErrDocumentOriginDrifted error is returned without writing to disk.
func (e *Engine) SaveFileWithOrigin(ctx context.Context, path string, expected DocumentOrigin) error {
	if e.IsExternalPath(path) {
		return ErrReadOnlyExternal
	}
	abs, _, err := e.ResolvePath(path)
	if err != nil {
		return err
	}
	if expected.HasRoot {
		if err := e.VerifyRootIdentity(expected.Root); err != nil {
			e.evictIfDriftedAtPath(abs)
			return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
		}
		if err := e.VerifyPathInRootIdentity(abs, expected.Root); err != nil {
			e.evictIfDriftedAtPath(abs)
			return fmt.Errorf("%w: %w", ErrDocumentOriginDrifted, err)
		}
	}

	e.mu.RLock()
	doc := e.docs[abs]
	var curOrig DocumentOrigin
	var curVer uint64
	if doc != nil {
		doc.mu.Lock()
		curOrig = doc.origin
		doc.mu.Unlock()
		if doc.Buffer != nil {
			curVer = doc.Buffer.Version()
		}
	}
	e.mu.RUnlock()

	if doc == nil {
		return fmt.Errorf("%w: expected open document %s is no longer open", ErrDocumentOriginDrifted, abs)
	}
	if doc.IsDetached() {
		return ErrDocumentDetached
	}
	if expected.OpenGeneration != 0 && curOrig.OpenGeneration != expected.OpenGeneration {
		return fmt.Errorf("%w: open document generation mismatch for %s (%d != %d)", ErrDocumentOriginDrifted, abs, curOrig.OpenGeneration, expected.OpenGeneration)
	}
	if expected.HasRoot {
		if !curOrig.HasRoot {
			e.evictDriftedDocument(abs, doc, curOrig, curVer)
			return fmt.Errorf("%w: open document %s lacks workspace root identity", ErrDocumentOriginDrifted, abs)
		}
		match := false
		if expected.Root.registered && curOrig.Root.registered {
			match = strictRegisteredRootMatch(e, curOrig.Root, expected.Root)
		} else {
			match = curOrig.Root.SamePhysicalRoot(expected.Root)
		}
		if !match {
			if e.verifyDocumentOrigin(curOrig, abs) != nil {
				e.evictDriftedDocument(abs, doc, curOrig, curVer)
			}
			return fmt.Errorf("%w: open document %s belongs to a different physical root", ErrDocumentOriginDrifted, abs)
		}
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return err
	}
	if err := e.CheckWorkspaceFileWrite(path); err != nil {
		return err
	}
	if doc.ExternalReadOnly {
		return ErrReadOnlyExternal
	}
	cp, err := e.reserveCheckpointPaths(ctx, doc.AbsPath)
	if err != nil {
		return err
	}
	if err := e.saveDocumentInTurn(doc, cp); err != nil {
		return err
	}
	e.notifyChange()
	return nil
}

func (e *Engine) evictIfDriftedAtPath(abs string) {
	e.mu.RLock()
	doc := e.docs[abs]
	var orig DocumentOrigin
	var ver uint64
	if doc != nil {
		doc.mu.Lock()
		orig = doc.origin
		doc.mu.Unlock()
		if doc.Buffer != nil {
			ver = doc.Buffer.Version()
		}
	}
	e.mu.RUnlock()
	if doc != nil && (doc.IsDetached() || e.verifyDocumentOrigin(orig, abs) != nil) {
		e.evictDriftedDocument(abs, doc, orig, ver)
	}
}

func (e *Engine) saveDocument(doc *Document) error {
	return e.saveDocumentInTurn(doc, nil)
}

func (e *Engine) saveDocumentInTurn(doc *Document, cp *TurnCheckpoint) error {
	if doc == nil {
		return errors.New("document is nil")
	}
	if doc.ExternalReadOnly {
		return ErrReadOnlyExternal
	}
	release, err := e.reserveSourceWrite(doc.AbsPath)
	if err != nil {
		return err
	}
	defer release()
	if err := e.verifyLiveDocument(doc); err != nil {
		return err
	}
	if doc.sourceStale.Load() {
		return fmt.Errorf("%w: reopen the file before saving", ErrEditorFileConflict)
	}
	if doc.Meta().BinaryFile {
		return fmt.Errorf("cannot save binary file %s as text", doc.GetRelPath())
	}
	snap := doc.Buffer.Snapshot()
	savedVer := snap.Version()
	var sb strings.Builder
	if _, err := snap.WriteTo(&sb); err != nil {
		return err
	}
	data := []byte(sb.String())

	// Short exclusive critical section for final origin verification and disk write.
	unlockMut, err := e.lockFSMutation(context.Background())
	if err != nil {
		return err
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		unlockMut()
		return err
	}
	if err := e.CheckWorkspaceFileWrite(doc.AbsPath); err != nil {
		unlockMut()
		return err
	}
	orig := doc.Origin()
	var writeErr error
	if orig.HasRoot && !orig.externalSymlinkTarget {
		writeErr = writeFileInVerifiedRoot(orig.Root, doc.AbsPath, data)
	} else {
		writeErr = os.WriteFile(doc.AbsPath, data, 0o644)
	}
	unlockMut()
	if writeErr != nil {
		return fmt.Errorf("write %s: %w", doc.GetRelPath(), writeErr)
	}

	e.recordCheckpointSave(cp, doc.AbsPath, data)
	savedClean := false
	if doc.Buffer.Version() == savedVer {
		doc.Buffer.MarkSaved()
		if doc.Buffer.Version() == savedVer {
			savedClean = true
			doc.Original.Reset(sb.String())
		}
	}
	if savedClean {
		doc.setFileMetaWithSavedVer(int64(len(data)), false, savedVer)
	} else {
		doc.setDirtyFileMetaAfterSave(int64(doc.Buffer.Len()), int64(len(data)), savedVer)
	}
	if strings.EqualFold(filepath.Base(doc.AbsPath), ".editorconfig") {
		e.invalidateEditorConfigCache()
	}
	writtenLarge := IsLargeFile(int64(len(data)))
	currentLarge := IsLargeFile(int64(doc.Buffer.Len()))
	if writtenLarge || currentLarge {
		if currentLarge || savedClean {
			e.detachDocumentFromLSP(doc)
		}
		if writtenLarge && doc.VirtualURI == "" && doc.URI != "" {
			if client := e.getLSPForDoc(doc); client != nil {
				_ = client.DidChangeWatchedFiles([]lsp.FileEvent{{
					URI:  doc.URI,
					Type: lsp.FileChanged,
				}})
			}
		}
		if !currentLarge && !savedClean {
			e.EnsureLSPForDoc(doc)
			e.syncDocToLSP(doc)
		}
	} else {
		e.EnsureLSPForDoc(doc)
		e.syncDocToLSP(doc)
		if savedClean && doc.VirtualURI == "" {
			if client := e.getLSPForDoc(doc); client != nil {
				_ = client.DidSave(doc.URI, sb.String())
			}
		}
	}
	return nil
}

// ApplyCodeActionViaService applies a CodeAction's WorkspaceEdit using the
// standard Service ReadFile/EditFile/FormatFile methods so it works uniformly
// across IPC proxies and local engines.
func ApplyCodeActionViaService(ctx context.Context, svc Service, action CodeActionInfo) ([]string, error) {
	if action.Edit != nil {
		fileEdits := action.Edit.FileEdits()
		if len(fileEdits) == 0 {
			return nil, nil
		}
		uris := make([]string, 0, len(fileEdits))
		for uri := range fileEdits {
			uris = append(uris, uri)
		}
		sort.Strings(uris)
		touched := make([]string, 0, len(uris))
		for _, uri := range uris {
			absPath := filepath.Clean(lsp.URIToPath(uri))
			rd, err := svc.ReadFile(ctx, absPath, 0, 0)
			if err != nil {
				return touched, fmt.Errorf("read %s: %w", absPath, err)
			}
			tmpBuf := editor.NewBuffer(rd.Content)
			applyLSPEditsToBuffer(tmpBuf, fileEdits[uri])
			res, err := svc.EditFile(ctx, EditRequest{
				Path:     absPath,
				NewText:  tmpBuf.String(),
				FullFile: true,
			})
			if err != nil {
				return touched, fmt.Errorf("edit %s: %w", absPath, err)
			}
			if res != nil && res.RelPath != "" {
				touched = append(touched, res.RelPath)
			} else {
				touched = append(touched, rd.RelPath)
			}
		}
		sort.Strings(touched)
		return touched, nil
	}
	if action.Command != nil {
		return nil, fmt.Errorf("code action %q requires server command %q which is only supported on direct engine connections", action.Title, action.Command.Command)
	}
	return nil, fmt.Errorf("code action %q contains neither workspace edits nor a command", action.Title)
}

func (e *Engine) Diagnostics(ctx context.Context, path string) ([]DiagnosticInfo, error) {
	var filterAbs string
	if strings.TrimSpace(path) != "" {
		doc, err := e.GetOrOpenDocument(path)
		if err != nil {
			return nil, err
		}
		_ = e.waitForLSP(ctx, doc)
		e.syncDocToLSP(doc)
		filterAbs = doc.AbsPath
	}

	e.mu.RLock()
	defer e.mu.RUnlock()

	var out []DiagnosticInfo
	for abs, list := range e.diags {
		if filterAbs != "" && abs != filterAbs {
			continue
		}
		rel := e.VirtualRelPath(abs)
		for _, d := range list {
			out = append(out, DiagnosticInfo{
				Path:     abs,
				RelPath:  rel,
				Line:     d.Range.Start.Line + 1,
				Col:      d.Range.Start.Character + 1,
				EndLine:  d.Range.End.Line + 1,
				EndCol:   d.Range.End.Character + 1,
				Severity: severityName(d.Severity),
				Source:   d.Source,
				Message:  d.Message,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RelPath != out[j].RelPath {
			return out[i].RelPath < out[j].RelPath
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Col < out[j].Col
	})
	return out, nil
}

func (e *Engine) Hover(ctx context.Context, path string, line, col int) (*HoverInfo, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := lsp.Position{Line: max(0, line-1), Character: max(0, col-1)}
	h, err := client.Hover(ctx, doc.URI, pos)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return &HoverInfo{Text: "", Line: line, Col: col}, nil
	}
	return &HoverInfo{Text: h.PlainText(), Line: line, Col: col}, nil
}

func (e *Engine) Definition(ctx context.Context, path string, line, col int) ([]LocationInfo, error) {
	return e.queryLocations(ctx, path, line, col, func(c *lsp.Client, uri string, pos lsp.Position) ([]lsp.Location, error) {
		return c.Definition(ctx, uri, pos)
	})
}

func (e *Engine) References(ctx context.Context, path string, line, col int, includeDecl bool) ([]LocationInfo, error) {
	return e.queryLocations(ctx, path, line, col, func(c *lsp.Client, uri string, pos lsp.Position) ([]lsp.Location, error) {
		return c.References(ctx, uri, pos, includeDecl)
	})
}

func (e *Engine) Implementations(ctx context.Context, path string, line, col int) ([]LocationInfo, error) {
	return e.queryLocations(ctx, path, line, col, func(c *lsp.Client, uri string, pos lsp.Position) ([]lsp.Location, error) {
		return c.Implementation(ctx, uri, pos)
	})
}

func (e *Engine) queryLocations(ctx context.Context, path string, line, col int, fn func(*lsp.Client, string, lsp.Position) ([]lsp.Location, error)) ([]LocationInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	return e.queryDocLocations(ctx, doc, line, col, fn)
}

func (e *Engine) queryDocLocations(ctx context.Context, doc *Document, line, col int, fn func(*lsp.Client, string, lsp.Position) ([]lsp.Location, error)) ([]LocationInfo, error) {
	if doc == nil {
		return nil, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !e.isCurrentDoc(doc) {
		return nil, context.Canceled
	}
	syncState := e.docLSPSyncState(doc)
	if syncState == lspSyncUnsyncedLarge {
		if doc.Meta().BinaryFile {
			return nil, fmt.Errorf("LSP queries are unavailable for binary file %s", doc.GetRelPath())
		}
		if doc.Buffer != nil && IsLargeFile(int64(doc.Buffer.Len())) {
			doc.SetFileMeta(int64(doc.Buffer.Len()), true)
		}
		e.detachDocumentFromLSP(doc)
		return nil, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before querying LSP", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
	}
	var client *lsp.Client
	if syncState == lspSyncCleanLargeOnDisk {
		client = e.getLSPForDoc(doc)
	} else {
		client = e.waitForLSP(ctx, doc)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !e.isCurrentDoc(doc) {
		return nil, context.Canceled
	}
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	if syncState == lspSyncNormal {
		e.syncDocToLSP(doc)
		if !e.isCurrentDoc(doc) {
			return nil, context.Canceled
		}
		if e.docLSPSyncState(doc) == lspSyncUnsyncedLarge {
			return nil, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before querying LSP", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
		}
	}
	pos := lsp.Position{Line: max(0, line-1), Character: max(0, col-1)}
	locs, err := fn(client, doc.URI, pos)
	if err != nil {
		return nil, err
	}
	out := make([]LocationInfo, 0, len(locs))
	fileLines := make(map[string][]string)
	for _, l := range locs {
		abs := filepath.Clean(lsp.URIToPath(l.URI))
		rawLine, ok := e.readRawLineCached(fileLines, abs, l.Range.Start.Line)
		byteCol := l.Range.Start.Character + 1
		if ok {
			byteCol = utf16UnitsToByteCol(rawLine, l.Range.Start.Character) + 1
		}
		out = append(out, LocationInfo{
			Path:    abs,
			RelPath: e.VirtualRelPath(abs),
			Line:    l.Range.Start.Line + 1,
			Col:     byteCol,
			Preview: strings.TrimSpace(rawLine),
		})
	}
	return out, nil
}

func (e *Engine) DocumentSymbols(ctx context.Context, path string) ([]SymbolInfo, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	client := e.waitForLSP(ctx, doc)
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	syms, err := client.DocumentSymbols(ctx, doc.URI)
	if err != nil {
		return nil, err
	}
	return convertSymbols(syms), nil
}

const (
	editorConfigCacheTTL        = 2 * time.Second
	maxEditorConfigCacheEntries = 256
)

type editorConfigCacheEntry struct {
	root string
	cfg  EditorConfig
	at   time.Time
}

func (e *Engine) invalidateEditorConfigCache() {
	e.editorCfgMu.Lock()
	clear(e.editorCfgCache)
	e.editorCfgMu.Unlock()
}

// EditorConfigFor resolves the effective .editorconfig settings for absPath
// within its owning workspace root so callers (editor tabs, statusbar, formatters)
// can inspect indent style, tab size, EOL, and whitespace normalization rules.
// Results are cached briefly (and invalidated on .editorconfig saves/watcher
// events) so repeated lookups never hammer the filesystem.
func (e *Engine) EditorConfigFor(absPath string) EditorConfig {
	if isEmptyEnginePath(absPath) {
		return EditorConfig{}
	}
	if !filepath.IsAbs(absPath) {
		if resolved, _, err := e.ResolvePath(absPath); err == nil {
			absPath = resolved
		}
	}
	cleanAbs := safeCleanEnginePath(absPath)
	root := e.RootDirForPath(cleanAbs)

	e.editorCfgMu.Lock()
	if ent, ok := e.editorCfgCache[cleanAbs]; ok && ent.root == root && time.Since(ent.at) < editorConfigCacheTTL {
		cfg := cloneEditorConfig(ent.cfg)
		e.editorCfgMu.Unlock()
		return cfg
	}
	e.editorCfgMu.Unlock()

	e.editorCfgParseCount.Add(1)
	cfg := ParseEditorConfig(root, cleanAbs)

	e.editorCfgMu.Lock()
	if e.editorCfgCache == nil {
		e.editorCfgCache = make(map[string]editorConfigCacheEntry)
	}
	if _, exists := e.editorCfgCache[cleanAbs]; !exists && len(e.editorCfgCache) >= maxEditorConfigCacheEntries {
		now := time.Now()
		for k, v := range e.editorCfgCache {
			if now.Sub(v.at) >= editorConfigCacheTTL {
				delete(e.editorCfgCache, k)
			}
		}
		if len(e.editorCfgCache) >= maxEditorConfigCacheEntries {
			clear(e.editorCfgCache)
		}
	}
	e.editorCfgCache[cleanAbs] = editorConfigCacheEntry{
		root: root,
		cfg:  cloneEditorConfig(cfg),
		at:   time.Now(),
	}
	e.editorCfgMu.Unlock()
	return cfg
}

// SetFormatterConfig updates per-language formatter selection and import organization rules.
func (e *Engine) SetFormatterConfig(cfg FormatterConfig) {
	cloned := make(map[string]string, len(cfg.Formatters))
	for k, v := range cfg.Formatters {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			cloned[k] = v
		}
	}
	e.toolsMu.Lock()
	e.formatterCfg = FormatterConfig{
		Formatters:      cloned,
		OrganizeImports: cfg.OrganizeImports,
	}
	e.toolsMu.Unlock()
}

func (e *Engine) formatterConfigSnapshot() FormatterConfig {
	e.toolsMu.RLock()
	defer e.toolsMu.RUnlock()
	cloned := make(map[string]string, len(e.formatterCfg.Formatters))
	for k, v := range e.formatterCfg.Formatters {
		cloned[k] = v
	}
	return FormatterConfig{
		Formatters:      cloned,
		OrganizeImports: e.formatterCfg.OrganizeImports,
	}
}

// FormatDocument formats doc according to the user's configured per-language
// formatter ("auto", "lsp"/"gopls", "none", explicit CLI tool like gofmt/goimports/
// gofumpt/prettier/biome/ruff/black/rustfmt/google-java-format, or custom command),
// optionally organizing imports and applying .editorconfig normalization.
func (e *Engine) FormatDocument(ctx context.Context, doc *Document) (*EditResult, error) {
	return e.formatDocument(ctx, doc, false)
}

func (e *Engine) formatDocument(ctx context.Context, doc *Document, fromTool bool) (*EditResult, error) {
	if doc == nil {
		return nil, errors.New("document is nil")
	}
	if doc.ExternalReadOnly {
		return nil, ErrReadOnlyExternal
	}
	release, err := e.reserveSourceWrite(doc.AbsPath)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, err
	}
	if doc.Meta().BinaryFile {
		return nil, fmt.Errorf("cannot format binary file %s", doc.GetRelPath())
	}

	// Reserve before running a formatter, but only snapshot a real edit.
	// Rejected files (notably binary files with empty editor buffers) and
	// unchanged results must never be written back by a later restore.
	var cp *TurnCheckpoint
	if fromTool {
		var err error
		cp, err = e.reserveCheckpointPaths(ctx, doc.AbsPath)
		if err != nil {
			return nil, err
		}
	}
	captured := false
	beforeChange := func() {
		if cp != nil && !captured {
			e.captureSnapshot(cp, doc.AbsPath)
			captured = true
		}
	}
	var driftErr error
	replaceText := func(src, out string) bool {
		if out == src {
			return true
		}
		if err := e.verifyLiveDocument(doc); err != nil {
			driftErr = err
			return false
		}
		beforeChange()
		doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: out})
		return true
	}

	ec := e.EditorConfigFor(doc.AbsPath)
	tabSize, insertSpaces := formatIndentForLanguage(doc.LanguageID)
	tabSize = ec.EffectiveTabSize(tabSize)
	insertSpaces = ec.EffectiveInsertSpaces(insertSpaces)

	fcfg := e.formatterConfigSnapshot()
	group := FormatterGroupForPath(doc.AbsPath, doc.LanguageID)
	selected := strings.TrimSpace(fcfg.Formatters[group])
	if selected == "" {
		selected = "auto"
	}
	selectedLower := strings.ToLower(selected)

	startVer := doc.Buffer.Version()
	formatted := false
	usedTool := ""

	runLSPFormat := func() bool {
		client := e.getLSPForDoc(doc)
		if client == nil || doc.IsLargeFile() {
			return false
		}
		e.syncDocToLSP(doc)
		if fcfg.OrganizeImports {
			_, _ = e.OrganizeImports(ctx, doc)
		}
		edits, err := client.Formatting(ctx, doc.URI, tabSize, insertSpaces)
		if err != nil {
			return false
		}
		if len(edits) > 0 {
			if err := e.verifyLiveDocument(doc); err != nil {
				driftErr = err
				return false
			}
			bufEdits := make([]editor.Edit, 0, len(edits))
			for _, ed := range edits {
				bufEdits = append(bufEdits, editor.Edit{
					Start: lspPosToOffset(doc.Buffer, ed.Range.Start),
					End:   lspPosToOffset(doc.Buffer, ed.Range.End),
					Text:  ed.NewText,
				})
			}
			// Apply from bottom to top so earlier offsets remain valid.
			sort.Slice(bufEdits, func(i, j int) bool { return bufEdits[i].Start > bufEdits[j].Start })
			beforeChange()
			doc.Buffer.Transact(func() {
				for _, be := range bufEdits {
					doc.Buffer.EditRemote(be)
				}
			})
		}
		usedTool = "LSP"
		if name, _ := e.LSPStatusForDoc(doc); name != "" {
			usedTool = name
		}
		return true
	}

	docRoot := e.RootDirForPath(doc.AbsPath)
	switch selectedLower {
	case "none", "off":
		formatted = true
		usedTool = "none"
	case "auto":
		formatted = runLSPFormat()
		if driftErr != nil {
			return nil, driftErr
		}
		if !formatted {
			src := doc.Buffer.String()
			out, tool, fErr := FormatWithExternalTool(ctx, docRoot, doc.AbsPath, src)
			if fErr == nil {
				if !replaceText(src, out) {
					return nil, driftErr
				}
				formatted = true
				usedTool = tool
			} else if !errors.Is(fErr, ErrNoFormatter) {
				return nil, fErr
			} else if !ec.HasNormalization() {
				return nil, e.lspNotReadyError(doc)
			}
		}
	case "lsp", "gopls":
		formatted = runLSPFormat()
		if driftErr != nil {
			return nil, driftErr
		}
		if !formatted {
			if group == "go" {
				src := doc.Buffer.String()
				out, tool, fErr := FormatWithSelectedTool(ctx, docRoot, doc.AbsPath, src, "gofmt")
				if fErr != nil {
					return nil, fErr
				}
				if !replaceText(src, out) {
					return nil, driftErr
				}
				formatted = true
				usedTool = tool
			} else if !ec.HasNormalization() {
				return nil, e.lspNotReadyError(doc)
			}
		}
	default:
		// Explicit external CLI formatter or custom command chosen by user.
		if fcfg.OrganizeImports && selectedLower != "goimports" {
			if client := e.getLSPForDoc(doc); client != nil && !doc.IsLargeFile() {
				e.syncDocToLSP(doc)
				_, _ = e.OrganizeImports(ctx, doc)
			}
		}
		src := doc.Buffer.String()
		out, tool, fErr := FormatWithSelectedTool(ctx, docRoot, doc.AbsPath, src, selected)
		if fErr != nil {
			return nil, fErr
		}
		if !replaceText(src, out) {
			return nil, driftErr
		}
		formatted = true
		usedTool = tool
	}

	if ec.HasNormalization() {
		textNormCfg := ec
		textNormCfg.EndOfLine = ""
		if textNormCfg.HasNormalization() {
			cur := doc.Buffer.String()
			if !replaceText(cur, textNormCfg.ApplyNormalization(cur)) {
				return nil, driftErr
			}
		}
		if eol := ec.LineEndingString(); eol != "" && (doc.Buffer.LineEnding() != eol || doc.Buffer.MixedLineEndings()) {
			if err := e.verifyLiveDocument(doc); err != nil {
				return nil, err
			}
			beforeChange()
			doc.Buffer.SetLineEnding(eol)
		}
	}

	if doc.Buffer.Version() != startVer {
		if captured {
			e.markTurnEdit(doc.AbsPath, cp)
		}
		e.syncDocToLSP(doc)
		e.notifyChange()
	}

	return &EditResult{
		Path:      doc.AbsPath,
		RelPath:   doc.GetRelPath(),
		Modified:  doc.Buffer.Modified(),
		Saved:     false,
		Version:   doc.Buffer.Version(),
		Formatter: usedTool,
	}, nil
}

func (e *Engine) FormatFile(ctx context.Context, path string) (*EditResult, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	return e.formatDocument(ctx, doc, true)
}

func (e *Engine) ToggleBreakpoint(_ context.Context, path string, line int, condition, source string) (bool, error) {
	abs, rel, err := e.ResolvePath(path)
	if err != nil {
		return false, err
	}
	if line < 1 {
		return false, errors.New("line must be >= 1")
	}
	if source == "" {
		source = "user"
	}

	e.mu.Lock()
	m, ok := e.breakpoints[abs]
	if !ok {
		m = make(map[int]Breakpoint)
		e.breakpoints[abs] = m
	}
	var added bool
	if _, exists := m[line]; exists {
		delete(m, line)
		if len(m) == 0 {
			delete(e.breakpoints, abs)
		}
		added = false
	} else {
		m[line] = Breakpoint{
			Path:      abs,
			RelPath:   rel,
			Line:      line,
			Condition: condition,
			Source:    source,
		}
		added = true
	}
	e.mu.Unlock()

	// Sync updated file breakpoints to active Delve session if one is running.
	e.syncFileBreakpointsToDAP(abs)

	e.notifyChange()
	return added, nil
}

func (e *Engine) ListBreakpoints(_ context.Context) ([]Breakpoint, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var out []Breakpoint
	for _, m := range e.breakpoints {
		for _, bp := range m {
			if bp.Path != "" {
				bp.RelPath = e.VirtualRelPath(bp.Path)
			}
			bp.Enabled = cloneBoolPtr(bp.Enabled)
			out = append(out, bp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RelPath != out[j].RelPath {
			return out[i].RelPath < out[j].RelPath
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

// SetBreakpointCondition updates the condition expression on an existing breakpoint
// and syncs it immediately to any active Delve DAP debug session.
func (e *Engine) SetBreakpointCondition(path string, line int, condition string) error {
	abs, _, err := e.ResolvePath(path)
	if err != nil {
		return err
	}
	e.mu.Lock()
	m, ok := e.breakpoints[abs]
	if !ok {
		e.mu.Unlock()
		return errors.New("breakpoint not found")
	}
	bp, exists := m[line]
	if !exists {
		e.mu.Unlock()
		return errors.New("breakpoint not found")
	}
	bp.Condition = strings.TrimSpace(condition)
	m[line] = bp
	e.mu.Unlock()

	e.syncFileBreakpointsToDAP(abs)
	e.notifyChange()
	return nil
}

// UpdateBreakpointSpec updates an existing breakpoint's enabled state (when non-nil),
// condition, hit condition, and log message, syncing immediately to any active Delve session.
func (e *Engine) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	abs, _, err := e.ResolvePath(path)
	if err != nil {
		return err
	}
	e.mu.Lock()
	m, ok := e.breakpoints[abs]
	if !ok {
		e.mu.Unlock()
		return errors.New("breakpoint not found")
	}
	bp, exists := m[line]
	if !exists {
		e.mu.Unlock()
		return errors.New("breakpoint not found")
	}
	if enabled != nil {
		bp.Enabled = cloneBoolPtr(enabled)
	}
	bp.Condition = strings.TrimSpace(condition)
	bp.HitCondition = strings.TrimSpace(hitCondition)
	bp.LogMessage = strings.TrimSpace(logMessage)
	m[line] = bp
	e.mu.Unlock()

	e.syncFileBreakpointsToDAP(abs)
	e.notifyChange()
	return nil
}

// ToggleBreakpointEnabled flips an existing breakpoint between enabled and disabled,
// syncing immediately to any active Delve session, and returns the new enabled state.
func (e *Engine) ToggleBreakpointEnabled(path string, line int) (bool, error) {
	abs, _, err := e.ResolvePath(path)
	if err != nil {
		return false, err
	}
	e.mu.Lock()
	m, ok := e.breakpoints[abs]
	if !ok {
		e.mu.Unlock()
		return false, errors.New("breakpoint not found")
	}
	bp, exists := m[line]
	if !exists {
		e.mu.Unlock()
		return false, errors.New("breakpoint not found")
	}
	next := !bp.IsEnabled()
	bp.Enabled = &next
	m[line] = bp
	e.mu.Unlock()

	e.syncFileBreakpointsToDAP(abs)
	e.notifyChange()
	return next, nil
}

// BreakpointsMuted reports whether breakpoints are globally muted.
func (e *Engine) BreakpointsMuted() bool {
	e.dapMu.RLock()
	defer e.dapMu.RUnlock()
	return e.breakpointsMuted
}

// SetBreakpointsMuted toggles global breakpoint muting, pushing the change to the
// active Delve session when one is running.
func (e *Engine) SetBreakpointsMuted(ctx context.Context, muted bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.dapMu.Lock()
	e.breakpointsMuted = muted
	e.lastDebug.BreakpointsMuted = muted
	dc := e.dapClient
	e.dapMu.Unlock()

	if dc != nil && isDAPClientActive(dc) {
		e.dapBpMu.Lock()
		allBps := e.snapshotBreakpointsByFile()
		err := dc.SetBreakpointsMuted(ctx, muted, allBps)
		e.dapBpMu.Unlock()
		e.notifyChange()
		return err
	}
	e.notifyChange()
	return nil
}

// ExceptionBreakFilters returns a copy of the active DAP exception breakpoint filters.
func (e *Engine) ExceptionBreakFilters() []string {
	e.dapMu.RLock()
	defer e.dapMu.RUnlock()
	return append([]string(nil), e.exceptionFilters...)
}

// SetExceptionBreakFilters updates the DAP exception breakpoint filters (e.g. "panic")
// and pushes them to the active Delve session when one is running.
func (e *Engine) SetExceptionBreakFilters(ctx context.Context, filters []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cleaned := normalizeDebugStringList(filters)
	e.dapMu.Lock()
	e.exceptionFilters = cleaned
	e.lastDebug.ExceptionFilters = append([]string(nil), cleaned...)
	dc := e.dapClient
	e.dapMu.Unlock()

	if dc != nil && isDAPClientActive(dc) {
		err := dc.SetExceptionBreakpoints(ctx, cleaned)
		e.notifyChange()
		return err
	}
	e.notifyChange()
	return nil
}

// RestoreDebugSession restores persisted breakpoints, global mute state, exception
// filters, and watch expressions from a saved WorkspaceSession.
func (e *Engine) RestoreDebugSession(bps []config.SavedBreakpoint, muted bool, filters []string, watches []string) {
	nextBps := make(map[string]map[int]Breakpoint)
	for _, sb := range bps {
		if strings.TrimSpace(sb.Path) == "" || sb.Line < 1 {
			continue
		}
		abs, rel, err := e.ResolvePath(sb.Path)
		if err != nil {
			continue
		}
		src := strings.TrimSpace(sb.Source)
		if src == "" {
			src = "user"
		}
		m, ok := nextBps[abs]
		if !ok {
			m = make(map[int]Breakpoint)
			nextBps[abs] = m
		}
		m[sb.Line] = Breakpoint{
			Path:         abs,
			RelPath:      rel,
			Line:         sb.Line,
			Enabled:      cloneBoolPtr(sb.Enabled),
			Condition:    strings.TrimSpace(sb.Condition),
			HitCondition: strings.TrimSpace(sb.HitCondition),
			LogMessage:   strings.TrimSpace(sb.LogMessage),
			Source:       src,
		}
	}

	e.mu.Lock()
	e.breakpoints = nextBps
	e.mu.Unlock()

	normFilters := normalizeDebugStringList(filters)
	normWatches := normalizeDebugStringList(watches)

	e.dapMu.Lock()
	e.breakpointsMuted = muted
	e.exceptionFilters = normFilters
	e.debugWatches = normWatches
	e.lastDebug.BreakpointsMuted = muted
	e.lastDebug.ExceptionFilters = append([]string(nil), normFilters...)
	if e.dapClient == nil {
		e.lastDebug.Watches = emptyWatchVars(normWatches)
	}
	e.dapMu.Unlock()

	e.notifyChange()
}

// ExportSavedBreakpoints serializes all current breakpoints into workspace-portable
// config.SavedBreakpoint entries for WorkspaceSession persistence.
func (e *Engine) ExportSavedBreakpoints() []config.SavedBreakpoint {
	bps, _ := e.ListBreakpoints(context.Background())
	if len(bps) == 0 {
		return nil
	}
	out := make([]config.SavedBreakpoint, 0, len(bps))
	for _, bp := range bps {
		savedPath := bp.RelPath
		if savedPath == "" || strings.HasPrefix(savedPath, "..") {
			savedPath = bp.Path
		}
		out = append(out, config.SavedBreakpoint{
			Path:         savedPath,
			Line:         bp.Line,
			Enabled:      cloneBoolPtr(bp.Enabled),
			Condition:    bp.Condition,
			HitCondition: bp.HitCondition,
			LogMessage:   bp.LogMessage,
			Source:       bp.Source,
		})
	}
	return out
}

// ClearBreakpoints removes all breakpoints across all files and syncs the cleared
// state to any active Delve DAP session.
func (e *Engine) ClearBreakpoints() {
	e.mu.Lock()
	affected := make([]string, 0, len(e.breakpoints))
	for abs := range e.breakpoints {
		affected = append(affected, abs)
	}
	e.breakpoints = make(map[string]map[int]Breakpoint)
	e.mu.Unlock()

	for _, abs := range affected {
		e.syncFileBreakpointsToDAP(abs)
	}
	e.notifyChange()
}

// --- Shared Delve DAP Debugging, Test Runner & Profiler ---

// UsesModReadonly reports whether Go build/test/debug commands in this workspace
// should pass `-mod=readonly` due to an inconsistent vendor/ directory. Unlike
// checking LSPStatus alone, this works reliably even when gopls is lazy/idle or
// another language server is primary.
func (e *Engine) UsesModReadonly() bool {
	return e.usesModReadonly()
}

func (e *Engine) usesModReadonly() bool {
	if _, status := e.LSPStatusForLanguage("go"); strings.Contains(status, "-mod=readonly") {
		return true
	}
	if strings.Contains(e.LSPStatus(), "-mod=readonly") {
		return true
	}
	// Respect user setting DisableAutoModReadonly on the Go LSP config if explicitly disabled.
	e.lspMu.RLock()
	goCfg, hasGoCfg := e.lspConfigs["go"]
	e.lspMu.RUnlock()
	if hasGoCfg && goCfg.DisableAutoModReadonly {
		return false
	}

	vendorTxt := filepath.Join(e.rootDir, "vendor", "modules.txt")
	vInfo, err := os.Stat(vendorTxt)
	if err != nil {
		return false
	}
	var gmMtime int64
	if gmInfo, err := os.Stat(filepath.Join(e.rootDir, "go.mod")); err == nil {
		gmMtime = gmInfo.ModTime().UnixNano()
	}
	vmMtime := vInfo.ModTime().UnixNano()

	e.vendorMu.Lock()
	if e.vendorChecked && e.vendorGoModMtime == gmMtime && e.vendorModTxtMtime == vmMtime {
		res := e.vendorNeedsReadonly
		e.vendorMu.Unlock()
		return res
	}
	e.vendorMu.Unlock()

	needed := lsp.HasInconsistentVendor(e.rootDir)
	e.vendorMu.Lock()
	e.vendorChecked = true
	e.vendorGoModMtime = gmMtime
	e.vendorModTxtMtime = vmMtime
	e.vendorNeedsReadonly = needed
	e.vendorMu.Unlock()
	return needed
}

func (e *Engine) usesModReadonlyInDir(dir string) bool {
	if isEmptyEnginePath(dir) || sameDirPath(dir, e.rootDir) {
		return e.usesModReadonly()
	}
	e.lspMu.RLock()
	goCfg, hasGoCfg := e.lspConfigs["go"]
	e.lspMu.RUnlock()
	if hasGoCfg && goCfg.DisableAutoModReadonly {
		return false
	}
	return lsp.HasInconsistentVendor(dir)
}

// DiscoverMainPackages scans the workspace for runnable Go `package main` packages
// (checking root `.` and `cmd/*` first, plus any shallow `package main` directories),
// returning clean relative package patterns like `"."` or `"./cmd/web"`.
func (e *Engine) DiscoverMainPackages() []string {
	var found []string
	seen := make(map[string]bool)
	addPkg := func(dirAbs string) {
		rel, err := filepath.Rel(e.rootDir, dirAbs)
		if err != nil || strings.HasPrefix(rel, "..") {
			return
		}
		slash := filepath.ToSlash(rel)
		pkg := "."
		if slash != "." && slash != "" {
			pkg = "./" + slash
		}
		if !seen[pkg] {
			seen[pkg] = true
			found = append(found, pkg)
		}
	}

	dirHasPackageMain := func(dirAbs string) bool {
		entries, err := os.ReadDir(dirAbs)
		if err != nil {
			return false
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dirAbs, name))
			if err != nil {
				continue
			}
			if len(raw) > 2048 {
				raw = raw[:2048]
			}
			hasMainPkg := false
			hasBuildIgnore := false
			for _, line := range strings.Split(string(raw), "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "//go:build ignore") || strings.HasPrefix(t, "// +build ignore") {
					hasBuildIgnore = true
					break
				}
				if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*") || strings.HasPrefix(t, "*") {
					continue
				}
				if strings.HasPrefix(t, "package ") {
					fields := strings.Fields(t)
					if len(fields) >= 2 && fields[1] == "main" {
						hasMainPkg = true
					}
					break
				}
				break
			}
			if hasMainPkg && !hasBuildIgnore {
				return true
			}
		}
		return false
	}

	if dirHasPackageMain(e.rootDir) {
		addPkg(e.rootDir)
	}
	cmdDir := filepath.Join(e.rootDir, "cmd")
	if entries, err := os.ReadDir(cmdDir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			sub := filepath.Join(cmdDir, ent.Name())
			if dirHasPackageMain(sub) {
				addPkg(sub)
			}
		}
	}
	// If still empty, check one more level of non-ignored top-level dirs.
	if len(found) == 0 {
		if entries, err := os.ReadDir(e.rootDir); err == nil {
			for _, ent := range entries {
				name := ent.Name()
				if !ent.IsDir() || strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "build" || name == "dist" || name == "bin" {
					continue
				}
				sub := filepath.Join(e.rootDir, name)
				if dirHasPackageMain(sub) {
					addPkg(sub)
				}
			}
		}
	}
	return found
}

// PackageHasTests reports whether pkg (e.g. "." or "./app/service") contains at least one `*_test.go` file.
func (e *Engine) PackageHasTests(pkg string) bool {
	p := strings.TrimSpace(pkg)
	if p == "" || p == "." {
		p = "."
	}
	dir := p
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(e.rootDir, p)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), "_test.go") {
			return true
		}
	}
	return false
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func normalizeDebugStringList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func emptyWatchVars(exprs []string) []dap.Variable {
	if len(exprs) == 0 {
		return nil
	}
	out := make([]dap.Variable, len(exprs))
	for i, expr := range exprs {
		out[i] = dap.Variable{
			Name:         expr,
			EvaluateName: expr,
		}
	}
	return out
}

func isDAPClientActive(dc *dap.Client) bool {
	if dc == nil {
		return false
	}
	st := dc.Snapshot().State
	return st != "exited" && st != "error" && st != "idle"
}

func breakpointToDAPSpec(bp Breakpoint) dap.BreakpointSpec {
	return dap.BreakpointSpec{
		Line:         bp.Line,
		Enabled:      cloneBoolPtr(bp.Enabled),
		Condition:    bp.Condition,
		HitCondition: bp.HitCondition,
		LogMessage:   bp.LogMessage,
	}
}

func breakpointSpecEqual(a, b dap.BreakpointSpec) bool {
	return a.Line == b.Line &&
		a.IsEnabled() == b.IsEnabled() &&
		a.Condition == b.Condition &&
		a.HitCondition == b.HitCondition &&
		a.LogMessage == b.LogMessage
}

func breakpointSpecsEqual(a, b []dap.BreakpointSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !breakpointSpecEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func (e *Engine) snapshotBreakpointsByFile() map[string][]dap.BreakpointSpec {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[string][]dap.BreakpointSpec, len(e.breakpoints))
	for abs, m := range e.breakpoints {
		specs := make([]dap.BreakpointSpec, 0, len(m))
		for _, bp := range m {
			specs = append(specs, breakpointToDAPSpec(bp))
		}
		sort.Slice(specs, func(i, j int) bool { return specs[i].Line < specs[j].Line })
		out[abs] = specs
	}
	return out
}

// syncFileBreakpointsToDAP pushes absPath's breakpoints to the installed debug session.
// While a launch is still starting there is no client yet; DebugLaunch reads the
// breakpoints after the build and pushes later changes once it installs the client.
func (e *Engine) syncFileBreakpointsToDAP(absPath string) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return
	}
	go e.pushFileBreakpoints(dc, absPath)
}

// pushFileBreakpoints sends absPath's current breakpoints (an empty list clears them) to
// dc. Pushes are serialized and read the breakpoints under that lock, so the last one to
// reach Delve always carries the latest state even when toggles race.
func (e *Engine) pushFileBreakpoints(dc *dap.Client, absPath string) {
	e.dapBpMu.Lock()
	defer e.dapBpMu.Unlock()
	bps := e.BreakpointsForFile(absPath)
	specs := make([]dap.BreakpointSpec, 0, len(bps))
	for _, bp := range bps {
		specs = append(specs, breakpointToDAPSpec(bp))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = dc.SetBreakpoints(ctx, absPath, specs)
}

// changedBreakpointFiles lists (sorted) the files whose breakpoints in current differ
// from those in sent, including files that had breakpoints in sent but none now.
func changedBreakpointFiles(sent, current map[string][]dap.BreakpointSpec) []string {
	var out []string
	for path, specs := range current {
		if !breakpointSpecsEqual(specs, sent[path]) {
			out = append(out, path)
		}
	}
	for path, specs := range sent {
		if _, listed := current[path]; !listed && len(specs) > 0 {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// DebugLaunch starts a new Delve DAP session with all shared user + AI breakpoints.
func (e *Engine) DebugLaunch(ctx context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	if cfg.Mode == "" {
		cfg.Mode = "debug"
	}
	isAttachOrRemote := cfg.Mode == "attach" || cfg.Mode == "remote" || cfg.ProcessID > 0
	launchRoot := e.rootDir
	if !isEmptyEnginePath(cfg.WorkDir) {
		wd := cfg.WorkDir
		if r, err := e.ResolveWorkspaceRoot(wd); err == nil {
			launchRoot = r.Dir
			if sameDirPath(r.Dir, wd) || strings.EqualFold(r.Name, strings.TrimSuffix(filepath.ToSlash(wd), "/")) {
				cfg.WorkDir = r.Dir
				if !isAttachOrRemote {
					localProg, pErr := resolvePkgInTargetRoot(r, strings.TrimSpace(cfg.Program))
					if pErr != nil {
						return nil, pErr
					}
					cfg.Program = localProg
				}
			} else if !filepath.IsAbs(wd) {
				if absWD, _, rErr := e.ResolvePath(wd); rErr == nil {
					cfg.WorkDir = absWD
				}
			}
		} else if filepath.IsAbs(wd) {
			launchRoot = e.RootDirForPath(wd)
		} else {
			return nil, err
		}
	} else if !isAttachOrRemote && strings.TrimSpace(cfg.Program) != "" {
		if r, localProg, err := e.ResolveRootAndPackage("", cfg.Program); err == nil {
			launchRoot = r.Dir
			cfg.Program = localProg
		}
	}
	if !isAttachOrRemote && strings.TrimSpace(cfg.Program) == "" {
		cfg.Program = "."
	}

	launchCtx, launchCancel := context.WithCancel(ctx)
	myLaunchDone := make(chan struct{})
	defer func() {
		close(myLaunchDone)
		e.dapMu.Lock()
		if e.dapLaunchDone == myLaunchDone {
			e.dapLaunchDone = nil
		}
		e.dapMu.Unlock()
	}()

	// Cancel any in-flight launch & close any previous session first, waiting for
	// prior teardown to complete so listening ports are released before relaunch.
	e.dapMu.Lock()
	prev := e.dapClient
	prevCancel := e.dapLaunchCancel
	prevCloseDone := e.dapCloseDone
	prevLaunchDone := e.dapLaunchDone
	initMuted := e.breakpointsMuted
	initFilters := append([]string(nil), e.exceptionFilters...)
	initWatches := append([]string(nil), e.debugWatches...)
	if !cfg.BreakpointsMuted && initMuted {
		cfg.BreakpointsMuted = true
	}
	if len(cfg.ExceptionFilters) == 0 && len(initFilters) > 0 {
		cfg.ExceptionFilters = append([]string(nil), initFilters...)
	}
	if len(cfg.Watches) == 0 && len(initWatches) > 0 {
		cfg.Watches = append([]string(nil), initWatches...)
	}
	e.dapClient = nil
	e.dapLaunchSeq++
	mySeq := e.dapLaunchSeq
	e.dapLaunchCancel = launchCancel
	e.dapLaunchDone = myLaunchDone
	var myCloseDone chan struct{}
	if prev != nil {
		myCloseDone = make(chan struct{})
		e.dapCloseDone = myCloseDone
	}
	startLine := fmt.Sprintf("正在编译并启动 Delve (%s · %s)...", cfg.Mode, cfg.Program)
	if cfg.Mode == "remote" {
		startLine = fmt.Sprintf("正在连接远端 Delve (%s)...", cfg.RemoteAddr)
	} else if cfg.Mode == "attach" || cfg.ProcessID > 0 {
		startLine = fmt.Sprintf("正在 Attach Delve 到进程 PID %d...", cfg.ProcessID)
	}
	e.lastDebug = dap.Snapshot{
		State:            "starting",
		Mode:             cfg.Mode,
		Program:          cfg.Program,
		BreakpointsMuted: cfg.BreakpointsMuted,
		ExceptionFilters: append([]string(nil), cfg.ExceptionFilters...),
		Watches:          emptyWatchVars(cfg.Watches),
		Output:           []string{startLine},
	}
	e.dapMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	if prevCloseDone != nil {
		select {
		case <-prevCloseDone:
		case <-launchCtx.Done():
		}
	}
	if prevLaunchDone != nil {
		select {
		case <-prevLaunchDone:
		case <-launchCtx.Done():
		}
	}
	if prev != nil {
		_ = prev.Close()
		close(myCloseDone)
		e.dapMu.Lock()
		if e.dapCloseDone == myCloseDone {
			e.dapCloseDone = nil
		}
		e.dapMu.Unlock()
	}
	if launchCtx.Err() != nil {
		launchCancel()
		return nil, launchCtx.Err()
	}
	e.notifyChange()

	if !isAttachOrRemote && e.usesModReadonlyInDir(launchRoot) && !strings.Contains(cfg.BuildFlags, "-mod=") {
		if strings.TrimSpace(cfg.BuildFlags) == "" {
			cfg.BuildFlags = "-mod=readonly"
		} else {
			cfg.BuildFlags = strings.TrimSpace(cfg.BuildFlags) + " -mod=readonly"
		}
	}

	var collectedOutput []string
	var collectedMu sync.Mutex

	// Breakpoints are read once the program is built (toggles made while compiling are
	// included); sentBps records them so later changes can be pushed after install.
	var (
		sentMu  sync.Mutex
		sentBps map[string][]dap.BreakpointSpec
	)
	readBreakpoints := func() map[string][]dap.BreakpointSpec {
		bps := e.snapshotBreakpointsByFile()
		sentMu.Lock()
		sentBps = bps
		sentMu.Unlock()
		return bps
	}
	dc, err := dap.StartWithBreakpoints(launchCtx, launchRoot, cfg, readBreakpoints, func(snap dap.Snapshot) {
		collectedMu.Lock()
		if len(snap.Output) > 0 {
			collectedOutput = append([]string(nil), snap.Output...)
		}
		collectedMu.Unlock()
		e.applyDebugSnapshot(mySeq, snap)
	})
	if err != nil {
		launchCancel()
		collectedMu.Lock()
		outLines := append([]string(nil), collectedOutput...)
		collectedMu.Unlock()

		e.dapMu.Lock()
		if e.dapLaunchSeq == mySeq {
			e.dapLaunchCancel = nil
			// Bump sequence so any late readLoop defer callbacks from the closed
			// failed client cannot overwrite this error/cancelled snapshot.
			e.dapLaunchSeq++
			// If user explicitly cancelled the launch via Stop, leave it idle cleanly.
			if errors.Is(err, context.Canceled) && ctx.Err() == nil {
				e.lastDebug = dap.Snapshot{
					State:   "idle",
					Mode:    cfg.Mode,
					Program: cfg.Program,
					Output:  append(outLines, "已取消调试启动。"),
				}
			} else {
				if len(outLines) == 0 {
					outLines = []string{startLine}
				}
				outLines = append(outLines, "错误: "+err.Error())
				e.lastDebug = dap.Snapshot{
					State:   "error",
					Mode:    cfg.Mode,
					Program: cfg.Program,
					Error:   err.Error(),
					Output:  outLines,
				}
			}
		}
		e.dapMu.Unlock()
		e.notifyChange()
		return nil, err
	}

	e.dapMu.Lock()
	if e.dapLaunchSeq != mySeq {
		// Superseded by a newer launch or Stop while we were starting.
		e.dapMu.Unlock()
		launchCancel()
		_ = dc.Close()
		return nil, context.Canceled
	}
	e.dapClient = dc
	e.dapLaunchCancel = nil
	snap := dc.Snapshot()
	e.lastDebug = snap
	curMuted := e.breakpointsMuted
	curFilters := append([]string(nil), e.exceptionFilters...)
	curWatches := append([]string(nil), e.debugWatches...)
	e.dapMu.Unlock()
	e.notifyChange()

	// Breakpoints toggled after they were sent but before the client was installed
	// (syncFileBreakpointsToDAP had no client to reach) are pushed now.
	sentMu.Lock()
	sent := sentBps
	sentMu.Unlock()
	for _, path := range changedBreakpointFiles(sent, e.snapshotBreakpointsByFile()) {
		e.pushFileBreakpoints(dc, path)
	}
	if curMuted != initMuted {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		e.dapBpMu.Lock()
		_ = dc.SetBreakpointsMuted(syncCtx, curMuted, e.snapshotBreakpointsByFile())
		e.dapBpMu.Unlock()
		syncCancel()
	}
	if !slices.Equal(curFilters, initFilters) {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = dc.SetExceptionBreakpoints(syncCtx, curFilters)
		syncCancel()
	}
	if !slices.Equal(curWatches, initWatches) {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = dc.SetWatches(syncCtx, curWatches)
		syncCancel()
	}
	snap = dc.Snapshot()
	return &snap, nil
}

// applyDebugSnapshot publishes a snapshot emitted by the session started as launch
// seq. Snapshots from a session that was since superseded, stopped or cleared (its
// seq is no longer current) are dropped so they cannot clobber the shared state.
func (e *Engine) applyDebugSnapshot(seq uint64, snap dap.Snapshot) {
	e.dapMu.Lock()
	if e.dapLaunchSeq != seq {
		e.dapMu.Unlock()
		return
	}
	prevLine := e.lastDebug.CurrentLine
	prevPath := e.lastDebug.CurrentPath
	e.lastDebug = snap
	e.dapMu.Unlock()

	if snap.State == "paused" && snap.CurrentPath != "" && (snap.CurrentPath != prevPath || snap.CurrentLine != prevLine) {
		e.notifyNavigate(snap.CurrentPath, snap.CurrentLine, 1)
	}
	e.notifyChange()
}

// DebugClear resets an idle/exited/errored debug snapshot back to the clean idle state.
func (e *Engine) DebugClear() {
	var stale *dap.Client
	var closeDone chan struct{}
	e.dapMu.Lock()
	if e.dapLaunchCancel == nil {
		if e.dapClient == nil {
			e.lastDebug = dap.Snapshot{State: "idle"}
		} else if st := e.dapClient.Snapshot().State; st == "exited" || st == "error" || st == "idle" {
			stale = e.dapClient
			e.dapClient = nil
			e.dapLaunchSeq++
			closeDone = make(chan struct{})
			e.dapCloseDone = closeDone
			e.lastDebug = dap.Snapshot{State: "idle"}
		}
	}
	e.dapMu.Unlock()
	if stale != nil {
		_ = stale.Close()
		close(closeDone)
		e.dapMu.Lock()
		if e.dapCloseDone == closeDone {
			e.dapCloseDone = nil
		}
		e.dapMu.Unlock()
	}
	e.notifyChange()
}

// DebugClearOutput empties the current debug session's buffered console output
// without stopping the running or paused target.
func (e *Engine) DebugClearOutput() {
	e.dapMu.Lock()
	dc := e.dapClient
	e.lastDebug.Output = nil
	e.lastDebug.OutputSeq++
	e.dapMu.Unlock()
	if dc != nil {
		dc.ClearOutput()
		return
	}
	e.notifyChange()
}

// DebugState returns the latest snapshot of the shared debug session.
func (e *Engine) DebugState(_ context.Context) (*dap.Snapshot, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	last := e.lastDebug
	muted := e.breakpointsMuted
	filters := append([]string(nil), e.exceptionFilters...)
	watches := append([]string(nil), e.debugWatches...)
	e.dapMu.RUnlock()

	if dc != nil {
		snap := dc.Snapshot()
		if snap.State == "exited" || snap.State == "error" || snap.State == "idle" {
			snap.BreakpointsMuted = muted
			snap.ExceptionFilters = filters
			snap.Watches = emptyWatchVars(watches)
		}
		return &snap, nil
	}
	if last.State == "" {
		last.State = "idle"
	}
	last.BreakpointsMuted = muted
	last.ExceptionFilters = filters
	last.Watches = emptyWatchVars(watches)
	return &last, nil
}

// DebugControl executes continue / step_over / step_in / step_out / pause / stop.
func (e *Engine) DebugControl(ctx context.Context, action string) (*dap.Snapshot, error) {
	act := strings.ToLower(strings.TrimSpace(action))
	if act == "stop" || act == "terminate" || act == "disconnect" {
		var closeDone chan struct{}
		e.dapMu.Lock()
		dc := e.dapClient
		cancelLaunch := e.dapLaunchCancel
		e.dapClient = nil
		e.dapLaunchCancel = nil
		if dc != nil {
			closeDone = make(chan struct{})
			e.dapCloseDone = closeDone
		}
		if cancelLaunch != nil || dc != nil {
			// Retire the session: snapshots it still emits (a late paused-state
			// refresh, exit events) must not overwrite the state published here.
			e.dapLaunchSeq++
		}
		stopSeq := e.dapLaunchSeq
		if cancelLaunch != nil {
			e.lastDebug = dap.Snapshot{State: "idle"}
		} else if dc != nil {
			// Show the session as ended right away; Close below may take a moment.
			ended := e.lastDebug
			ended.State = "exited"
			ended.CurrentPath, ended.CurrentRelPath, ended.CurrentLine = "", "", 0
			e.lastDebug = ended
		}
		e.dapMu.Unlock()
		if cancelLaunch != nil {
			cancelLaunch()
		}
		if cancelLaunch != nil || dc != nil {
			e.notifyChange()
		}
		if dc != nil {
			err := dc.Close()
			close(closeDone)
			e.dapMu.Lock()
			if e.dapCloseDone == closeDone {
				e.dapCloseDone = nil
			}
			e.dapMu.Unlock()
			if err != nil {
				return nil, err
			}
			snap := dc.Snapshot()
			e.dapMu.Lock()
			if e.dapLaunchSeq == stopSeq {
				e.lastDebug = snap
			}
			e.dapMu.Unlock()
			e.notifyChange()
			return &snap, nil
		}
		if cancelLaunch != nil {
			snap := dap.Snapshot{State: "idle"}
			return &snap, nil
		}
		return nil, errors.New("no active debug session")
	}

	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}

	var err error
	settle := false
	switch act {
	case "continue", "c":
		err = dc.Continue(ctx)
	case "step_over", "next", "n":
		err, settle = dc.StepOver(ctx), true
	case "step_in", "step", "s":
		err, settle = dc.StepIn(ctx), true
	case "step_out", "out":
		err, settle = dc.StepOut(ctx), true
	case "pause":
		err, settle = dc.Pause(ctx), true
	default:
		return nil, fmt.Errorf("unknown debug action %q (use continue, step_over, step_in, step_out, pause, stop)", action)
	}
	if err != nil {
		return nil, err
	}
	if settle {
		// Steps and pause complete asynchronously in Delve; wait briefly for the stop so
		// callers get the new paused location and can issue the next command right away.
		waitCtx, cancel := context.WithTimeout(ctx, debugStepSettleTimeout)
		snap := dc.WaitUntilStopped(waitCtx)
		cancel()
		return &snap, nil
	}
	snap := dc.Snapshot()
	return &snap, nil
}

// debugStepSettleTimeout bounds how long DebugControl waits for a step/pause to stop.
const debugStepSettleTimeout = 5 * time.Second

// DebugEval evaluates an expression in the paused stack frame.
func (e *Engine) DebugEval(ctx context.Context, expr string, frameID int) (*EvalResult, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	val, typ, err := dc.Evaluate(ctx, expr, frameID)
	if err != nil {
		return nil, err
	}
	return &EvalResult{Expression: expr, Result: val, Type: typ}, nil
}

// DebugEvaluateFull evaluates expr using Delve's "clipboard" DAP context so
// long strings and fields are returned untruncated for inspection & copying.
func (e *Engine) DebugEvaluateFull(ctx context.Context, expr string, frameID int) (*EvalResult, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	val, typ, err := dc.EvaluateClipboard(ctx, expr, frameID)
	if err != nil {
		return nil, err
	}
	return &EvalResult{Expression: expr, Result: val, Type: typ}, nil
}

// DebugSelectFrame switches the active stack frame and loads its locals.
func (e *Engine) DebugSelectFrame(ctx context.Context, frameID int) (*dap.Snapshot, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	if err := dc.SelectFrame(ctx, frameID); err != nil {
		return nil, err
	}
	snap := dc.Snapshot()
	if snap.CurrentPath != "" {
		e.notifyNavigate(snap.CurrentPath, snap.CurrentLine, 1)
	}
	return &snap, nil
}

// DebugSelectThread switches the active Goroutine and reloads its stack trace & locals.
func (e *Engine) DebugSelectThread(ctx context.Context, threadID int) (*dap.Snapshot, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	if err := dc.SelectThread(ctx, threadID); err != nil {
		return nil, err
	}
	snap := dc.Snapshot()
	if snap.CurrentPath != "" {
		e.notifyNavigate(snap.CurrentPath, snap.CurrentLine, 1)
	}
	return &snap, nil
}

// DebugExpandVariable lazily expands child fields/elements of a compound variable ref.
func (e *Engine) DebugExpandVariable(ctx context.Context, varRef int) ([]dap.Variable, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	return dc.ExpandVariable(ctx, varRef)
}

// DebugStepInTargets queries DAP stepInTargets for GoLand-style Smart Step Into (⇧F7).
func (e *Engine) DebugStepInTargets(ctx context.Context, frameID int) ([]dap.StepInTarget, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	return dc.StepInTargets(ctx, frameID)
}

// DebugStepInTarget steps directly into targetID returned by DebugStepInTargets.
func (e *Engine) DebugStepInTarget(ctx context.Context, targetID int) (*dap.Snapshot, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil {
		return nil, errors.New("no active debug session")
	}
	if err := dc.StepInTarget(ctx, targetID); err != nil {
		return nil, err
	}
	snap := dc.Snapshot()
	return &snap, nil
}

// DebugWatches returns the persisted list of debugger watch expressions.
func (e *Engine) DebugWatches(_ context.Context) ([]string, error) {
	e.dapMu.RLock()
	defer e.dapMu.RUnlock()
	return append([]string(nil), e.debugWatches...), nil
}

func (e *Engine) applyDebugWatches(ctx context.Context, exprs []string, dc *dap.Client) (*dap.Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if dc != nil {
		if err := dc.SetWatches(ctx, exprs); err != nil {
			e.notifyChange()
			return nil, err
		}
	}
	e.notifyChange()
	return e.DebugState(ctx)
}

// DebugSetWatches replaces the debugger watch expression list (trimming and
// deduplicating), pushes it to the active Delve session if running, and returns
// the updated debug snapshot.
func (e *Engine) DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error) {
	cleaned := normalizeDebugStringList(exprs)
	e.dapMu.Lock()
	e.debugWatches = cleaned
	dc := e.dapClient
	if dc == nil {
		e.lastDebug.Watches = emptyWatchVars(cleaned)
	}
	e.dapMu.Unlock()
	return e.applyDebugWatches(ctx, cleaned, dc)
}

// AddDebugWatch appends a new watch expression (trimming and deduplicating) and
// syncs it to any active debug session.
func (e *Engine) AddDebugWatch(ctx context.Context, expr string) (*dap.Snapshot, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, errors.New("watch expression is required")
	}
	e.dapMu.Lock()
	next := normalizeDebugStringList(append(append([]string(nil), e.debugWatches...), trimmed))
	e.debugWatches = next
	dc := e.dapClient
	if dc == nil {
		e.lastDebug.Watches = emptyWatchVars(next)
	}
	e.dapMu.Unlock()
	return e.applyDebugWatches(ctx, next, dc)
}

// RemoveDebugWatch removes the watch expression at index idx and syncs to any active session.
func (e *Engine) RemoveDebugWatch(ctx context.Context, idx int) (*dap.Snapshot, error) {
	e.dapMu.Lock()
	if idx < 0 || idx >= len(e.debugWatches) {
		e.dapMu.Unlock()
		return nil, fmt.Errorf("watch index %d out of range", idx)
	}
	next := make([]string, 0, len(e.debugWatches)-1)
	next = append(next, e.debugWatches[:idx]...)
	next = append(next, e.debugWatches[idx+1:]...)
	if len(next) == 0 {
		next = nil
	}
	e.debugWatches = next
	dc := e.dapClient
	if dc == nil {
		e.lastDebug.Watches = emptyWatchVars(next)
	}
	e.dapMu.Unlock()
	return e.applyDebugWatches(ctx, next, dc)
}

// UpdateDebugWatch updates the watch expression at index idx (trimming and deduplicating)
// and syncs to any active session.
func (e *Engine) UpdateDebugWatch(ctx context.Context, idx int, expr string) (*dap.Snapshot, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, errors.New("watch expression is required")
	}
	e.dapMu.Lock()
	if idx < 0 || idx >= len(e.debugWatches) {
		e.dapMu.Unlock()
		return nil, fmt.Errorf("watch index %d out of range", idx)
	}
	updated := append([]string(nil), e.debugWatches...)
	updated[idx] = trimmed
	next := normalizeDebugStringList(updated)
	e.debugWatches = next
	dc := e.dapClient
	if dc == nil {
		e.lastDebug.Watches = emptyWatchVars(next)
	}
	e.dapMu.Unlock()
	return e.applyDebugWatches(ctx, next, dc)
}

// DebugSetVariable mutates a variable inside parentRef via DAP setVariable on the
// active debug session.
func (e *Engine) DebugSetVariable(ctx context.Context, parentRef int, name, value string) (dap.Variable, error) {
	e.dapMu.RLock()
	dc := e.dapClient
	e.dapMu.RUnlock()
	if dc == nil || !isDAPClientActive(dc) {
		return dap.Variable{}, errors.New("no active debug session")
	}
	return dc.SetVariable(ctx, parentRef, name, value)
}

// DebugSetBreakpointsMuted implements DebugAdvancedController by toggling global
// breakpoint muting and returning the updated debug snapshot.
func (e *Engine) DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error) {
	if err := e.SetBreakpointsMuted(ctx, muted); err != nil {
		return nil, err
	}
	return e.DebugState(ctx)
}

// DebugSetExceptionFilters implements DebugAdvancedController by setting exception
// breakpoint filters and returning the updated debug snapshot.
func (e *Engine) DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error) {
	if err := e.SetExceptionBreakFilters(ctx, filters); err != nil {
		return nil, err
	}
	return e.DebugState(ctx)
}

type openDocRef struct {
	absPath string
	doc     *Document
}

// isEmptyEnginePath reports whether p is empty or consists solely of whitespace
// that does not refer to an actual filesystem entry. Legitimate filesystem
// paths with leading or trailing spaces (such as ".../project ") are preserved.
func isEmptyEnginePath(p string) bool {
	if p == "" {
		return true
	}
	if strings.TrimSpace(p) == "" {
		_, err := os.Lstat(p)
		return err != nil
	}
	return false
}

func containsEngineDotDot(p string) bool {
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

func makeAbsRawEnginePath(p string) string {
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

func splitRawEnginePathLast(p string) (parent, base string, ok bool) {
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

func safeCleanEnginePath(p string) string {
	if isEmptyEnginePath(p) {
		return ""
	}
	if !containsEngineDotDot(p) {
		return filepath.Clean(p)
	}
	if resolved, ok := canonicalizePathWithAncestors(p); ok && resolved != "" {
		return resolved
	}
	return p
}

func verifyPhysicalEngineDirMatch(requestedDir, execDir string) (os.FileInfo, error) {
	execInfo, err := os.Stat(execDir)
	if err != nil {
		return nil, err
	}
	if !execInfo.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", execDir)
	}
	if !isEmptyEnginePath(requestedDir) {
		reqInfo, reqErr := os.Stat(requestedDir)
		if reqErr != nil {
			return nil, fmt.Errorf("stat requested directory %q: %w", requestedDir, reqErr)
		}
		if !reqInfo.IsDir() || !os.SameFile(reqInfo, execInfo) {
			return nil, fmt.Errorf("resolved directory %q does not match physical identity of %q", execDir, requestedDir)
		}
	}
	return execInfo, nil
}

// engineDirIdentityPin wraps the shared gitidentity.GitExecutionIdentity while
// preserving direct field compatibility for internal engine callers.
type engineDirIdentityPin struct {
	rawDir           string
	startCanonPath   string
	startRawInfo     os.FileInfo
	startCanonInfo   os.FileInfo
	checkGitIdentity bool
	execID           gitidentity.GitExecutionIdentity
}

func enginePinFromExecutionIdentity(id gitidentity.GitExecutionIdentity) engineDirIdentityPin {
	if !id.Active() {
		return engineDirIdentityPin{}
	}
	return engineDirIdentityPin{
		rawDir:           id.RawDir(),
		startCanonPath:   id.CanonDir(),
		startRawInfo:     id.RawDirInfo(),
		startCanonInfo:   id.CanonDirInfo(),
		checkGitIdentity: id.HasGit(),
		execID:           id,
	}
}

func (p engineDirIdentityPin) normalizedExecID() gitidentity.GitExecutionIdentity {
	if p.execID.Active() {
		if !isEmptyEnginePath(p.rawDir) && p.execID.RawDir() != p.rawDir {
			return p.execID.WithRawDir(p.rawDir, p.startRawInfo)
		}
		return p.execID
	}
	if p.startCanonInfo == nil || isEmptyEnginePath(p.startCanonPath) {
		return gitidentity.GitExecutionIdentity{}
	}
	return gitidentity.BuildPhysicalFromInfo(p.rawDir, p.startCanonPath, p.startRawInfo, p.startCanonInfo)
}

func wrapEngineDirDriftErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gotools.ErrDirIdentityDrifted) {
		return err
	}
	return fmt.Errorf("%w: %w", gotools.ErrDirIdentityDrifted, err)
}

func (p engineDirIdentityPin) attachWatchTargets(ctx context.Context) context.Context {
	id := p.normalizedExecID()
	if !id.Active() {
		return gotools.WithTestDirWatchTarget(ctx, p.rawDir, p.startCanonPath, "")
	}
	idTargets := id.WatchTargets()
	if len(idTargets) == 0 {
		return gotools.WithTestDirWatchTarget(ctx, p.rawDir, p.startCanonPath, "")
	}
	var sharedVerifier func() error
	targets := make([]gotools.DirWatchTarget, 0, len(idTargets))
	for _, wt := range idTargets {
		if wt.Role == gitidentity.WatchRoleSharedReftable {
			if sharedVerifier == nil {
				sharedVerifier = id.NewSharedReftableVerifier()
			}
			targets = append(targets, gotools.DirWatchTarget{
				GitHeadPath:  wt.Path,
				Role:         gotools.WatchRoleSharedReftable,
				VerifyShared: sharedVerifier,
			})
			continue
		}
		targets = append(targets, gotools.DirWatchTarget{
			RawDir:      wt.RawDir,
			CanonDir:    wt.CanonDir,
			GitHeadPath: wt.Path,
			Role:        gotools.WatchRoleCritical,
		})
	}
	return gotools.WithTestDirWatchTargets(ctx, targets...)
}

func hasEngineGitRepoMetadata(canonDir string) bool {
	return gitidentity.HasRepoEntry(canonDir)
}

func (p engineDirIdentityPin) withGitIdentity(expectedGitDir, expectedBranch string, expectedDetached bool, wtInstanceID string, requireRootDotGit bool) (engineDirIdentityPin, error) {
	if err := p.verify(); err != nil {
		return engineDirIdentityPin{}, err
	}
	phys := p.normalizedExecID().PhysicalOnly()
	id, err := gitidentity.FromPhysicalWithGit(
		phys,
		gitidentity.StageExecution,
		expectedGitDir,
		expectedBranch,
		expectedDetached,
		"",
		wtInstanceID,
		requireRootDotGit,
	)
	if err != nil {
		return engineDirIdentityPin{}, wrapEngineDirDriftErr(err)
	}
	return enginePinFromExecutionIdentity(id), nil
}

func captureEngineDirIdentityPin(rawDir, execDir string) (engineDirIdentityPin, error) {
	canonInfo, err := verifyPhysicalEngineDirMatch(rawDir, execDir)
	if err != nil {
		return engineDirIdentityPin{}, err
	}
	startCanonPath := execDir
	if resolved, ok := canonicalizePathWithAncestors(execDir); ok && !isEmptyEnginePath(resolved) {
		startCanonPath = resolved
	}
	var rawInfo os.FileInfo
	if !isEmptyEnginePath(rawDir) {
		var rawErr error
		rawInfo, rawErr = os.Stat(rawDir)
		if rawErr != nil {
			return engineDirIdentityPin{}, fmt.Errorf("stat requested directory %q: %w", rawDir, rawErr)
		}
		if !rawInfo.IsDir() || !os.SameFile(rawInfo, canonInfo) {
			return engineDirIdentityPin{}, fmt.Errorf("resolved directory %q does not match physical identity of %q", startCanonPath, rawDir)
		}
		if resolvedRaw, ok := canonicalizePathWithAncestors(rawDir); !ok || resolvedRaw != startCanonPath {
			return engineDirIdentityPin{}, fmt.Errorf("canonical path of %q (%q) does not match %q", rawDir, resolvedRaw, startCanonPath)
		}
	}
	id := gitidentity.BuildPhysicalFromInfo(rawDir, startCanonPath, rawInfo, canonInfo)
	return enginePinFromExecutionIdentity(id), nil
}

// captureEngineExecutionPin captures both the physical directory identity and
// (when execDir belongs to a Git repository) the shared GitExecutionIdentity
// at StageExecution (preserving detached HEAD commit OID freeze).
func captureEngineExecutionPin(rawDir, execDir string) (engineDirIdentityPin, error) {
	pin, err := captureEngineDirIdentityPin(rawDir, execDir)
	if err != nil {
		return engineDirIdentityPin{}, err
	}
	if hasEngineGitRepoMetadata(pin.startCanonPath) {
		gitPin, gitErr := pin.withGitIdentity("", "", false, "", false)
		if gitErr != nil {
			return engineDirIdentityPin{}, gitErr
		}
		return gitPin, nil
	}
	return pin, nil
}

type testDirPinContextKey struct{}

// WithTestDirExecutionIdentity attaches a shared gitidentity.GitExecutionIdentity
// to ctx so Engine.RunTests, RunTestsInRoot, RunTestsWithTempSnapshot,
// RunGoCheck, RunProfile, RunProfileDiff, and RunBenchmarkSnapshot enforce that
// exact immutable identity (including frozen detached HEAD OID and reftable
// baselines).
func WithTestDirExecutionIdentity(ctx context.Context, id gitidentity.GitExecutionIdentity) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !id.Active() {
		return ctx
	}
	return context.WithValue(ctx, testDirPinContextKey{}, enginePinFromExecutionIdentity(id))
}

// WithTestDirPin attaches a pre-captured physical directory identity pin to ctx
// so Engine.RunTests, RunTestsInRoot, RunTestsWithTempSnapshot, RunGoCheck, and
// RunProfile verify against that immutable baseline instead of re-capturing a
// fresh pin on a potentially replaced directory.
func WithTestDirPin(ctx context.Context, rawDir, canonDir string, rawInfo, canonInfo os.FileInfo) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if canonInfo == nil || isEmptyEnginePath(canonDir) {
		return ctx
	}
	id := gitidentity.BuildPhysicalFromInfo(rawDir, canonDir, rawInfo, canonInfo)
	return context.WithValue(ctx, testDirPinContextKey{}, enginePinFromExecutionIdentity(id))
}

// WithTestDirPinWithGit attaches a pre-captured physical directory AND Git
// directory/branch/detached/worktree-instance identity pin to ctx so
// Engine.RunTests, RunTestsInRoot, RunTestsWithTempSnapshot, RunGoCheck, and
// RunProfile enforce both physical directory and Git branch/worktree/detached-OID
// identity against that immutable baseline.
func WithTestDirPinWithGit(
	ctx context.Context,
	rawDir, canonDir string,
	rawInfo, canonInfo os.FileInfo,
	gitDir, expectedBranch string,
	expectedDetached bool,
	wtInstanceID string,
) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if canonInfo == nil || isEmptyEnginePath(canonDir) {
		return ctx
	}
	phys := gitidentity.BuildPhysicalFromInfo(rawDir, canonDir, rawInfo, canonInfo)
	pin := enginePinFromExecutionIdentity(phys)
	wantGit := !isEmptyEnginePath(gitDir) || strings.TrimSpace(expectedBranch) != "" || expectedDetached || strings.TrimSpace(wtInstanceID) != ""
	if wantGit {
		if gitPin, err := pin.withGitIdentity(gitDir, expectedBranch, expectedDetached, wtInstanceID, false); err == nil {
			pin = gitPin
		} else {
			failedID := gitidentity.BuildFailedClosedGitIdentity(
				phys,
				gitidentity.StageExecution,
				gitDir,
				expectedBranch,
				expectedDetached,
				"",
				wtInstanceID,
				err,
			)
			pin = enginePinFromExecutionIdentity(failedID)
		}
	}
	return context.WithValue(ctx, testDirPinContextKey{}, pin)
}

func testDirPinFromContext(ctx context.Context) (engineDirIdentityPin, bool) {
	if ctx == nil {
		return engineDirIdentityPin{}, false
	}
	pin, ok := ctx.Value(testDirPinContextKey{}).(engineDirIdentityPin)
	if !ok || pin.startCanonInfo == nil || isEmptyEnginePath(pin.startCanonPath) {
		return engineDirIdentityPin{}, false
	}
	return pin, true
}

func (p engineDirIdentityPin) verify() error {
	id := p.normalizedExecID()
	if !id.Active() {
		return fmt.Errorf("%w: missing baseline physical directory identity", gotools.ErrDirIdentityDrifted)
	}
	if err := id.Verify(); err != nil {
		return wrapEngineDirDriftErr(err)
	}
	return nil
}

func (p engineDirIdentityPin) verifyTarget(requestedDir, execDir string) error {
	if err := p.verify(); err != nil {
		return err
	}
	id := p.normalizedExecID()
	if !isEmptyEnginePath(execDir) {
		if err := id.VerifyTargetDir(execDir); err != nil {
			return wrapEngineDirDriftErr(err)
		}
	}
	if !isEmptyEnginePath(requestedDir) {
		if err := id.VerifyTargetDir(requestedDir); err != nil {
			return wrapEngineDirDriftErr(err)
		}
	}
	return nil
}

func buildDirDriftTestReport(verifyMode string, driftErr error) *gotools.TestReport {
	msg := fmt.Sprintf("测试启动前目标物理目录已变更，结果已失效: %v", driftErr)
	return &gotools.TestReport{
		VerifyMode:         verifyMode,
		SnapshotIncomplete: true,
		SnapshotWarnings:   []string{msg},
		BuildErr:           msg,
		ExitErr:            msg,
	}
}

func (e *Engine) invalidateLastTestsIfDrifted() {
	e.toolsMu.RLock()
	rep := e.lastTests
	pin := e.lastTestsPin
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()
	if rep == nil {
		return
	}
	checkPin := pin
	if checkPin == nil {
		checkPin = rootPin
	}
	if checkPin != nil && checkPin.verify() != nil {
		e.toolsMu.Lock()
		if e.lastTests == rep && e.lastTestsPin == pin {
			e.lastTests = nil
			e.lastTestsPin = nil
		}
		e.toolsMu.Unlock()
	}
}

func (e *Engine) invalidateLastProfileIfDrifted() {
	e.toolsMu.RLock()
	rep := e.lastProfile
	pin := e.lastProfilePin
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()
	if rep == nil {
		return
	}
	checkPin := pin
	if checkPin == nil {
		checkPin = rootPin
	}
	if checkPin != nil && checkPin.verify() != nil {
		e.toolsMu.Lock()
		if e.lastProfile == rep && e.lastProfilePin == pin {
			e.lastProfile = nil
			e.lastProfilePin = nil
		}
		e.toolsMu.Unlock()
	}
}

// canonicalizePathWithAncestors resolves symlinks along p without trimming
// significant whitespace or lexically collapsing "<symlink>/.." before symlink
// resolution. If p does not yet exist on disk (e.g., an unsaved newly created
// buffer), it walks up to the deepest existing ancestor, resolves symlinks
// there, and reattaches the remaining raw path segments. Broken symlinks fail
// closed (returning ok=false) rather than pretending to be nonexistent files.
func canonicalizePathWithAncestors(p string) (string, bool) {
	if isEmptyEnginePath(p) {
		return "", false
	}
	raw := makeAbsRawEnginePath(p)
	if resolved, err := filepath.EvalSymlinks(raw); err == nil && !isEmptyEnginePath(resolved) {
		return filepath.Clean(resolved), true
	}
	var tail []string
	cur := raw
	for {
		if fi, lErr := os.Lstat(cur); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return raw, false
		}
		parent, base, ok := splitRawEnginePathLast(cur)
		if !ok || base == ".." {
			if containsEngineDotDot(raw) {
				return raw, false
			}
			return filepath.Clean(raw), false
		}
		tail = append(tail, base)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && !isEmptyEnginePath(resolved) {
			if info, stErr := os.Stat(resolved); stErr == nil && !info.IsDir() {
				return raw, false
			}
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), true
		}
	}
}

func (e *Engine) normalizeTargetDir(dir string) (string, string, bool) {
	targetDir := dir
	if isEmptyEnginePath(targetDir) && e != nil {
		targetDir = e.rootDir
	}
	if isEmptyEnginePath(targetDir) {
		return "", "", false
	}
	rawAbs := makeAbsRawEnginePath(targetDir)
	if resolved, ok := canonicalizePathWithAncestors(rawAbs); ok {
		if containsEngineDotDot(rawAbs) {
			return resolved, resolved, true
		}
		return filepath.Clean(rawAbs), resolved, true
	}
	if containsEngineDotDot(rawAbs) {
		return rawAbs, "", false
	}
	return filepath.Clean(rawAbs), "", false
}

func relPathUnderTargetDir(targetDir, resolvedTargetDir string, hasResolved bool, absPath string) (string, bool) {
	if targetDir == "" || absPath == "" {
		return "", false
	}
	if hasResolved {
		if resolvedAbs, ok := canonicalizePathWithAncestors(absPath); ok {
			if rel, within := pathWithinDir(resolvedTargetDir, resolvedAbs); within && rel != "" {
				return rel, true
			}
			return "", false
		}
	}
	if rel, ok := pathWithinDir(targetDir, absPath); ok && rel != "" {
		return rel, true
	}
	return "", false
}

func (e *Engine) snapshotOpenDocRefs() []openDocRef {
	if e == nil {
		return nil
	}
	type cand struct {
		absPath string
		doc     *Document
		origin  DocumentOrigin
		ver     uint64
	}
	e.mu.RLock()
	cands := make([]cand, 0, len(e.docs))
	for abs, d := range e.docs {
		if d == nil || d.Buffer == nil || d.ExternalReadOnly || d.VirtualURI != "" || abs == "" {
			continue
		}
		d.mu.Lock()
		orig := d.origin
		d.mu.Unlock()
		cands = append(cands, cand{
			absPath: abs,
			doc:     d,
			origin:  orig,
			ver:     d.Buffer.Version(),
		})
	}
	e.mu.RUnlock()

	refs := make([]openDocRef, 0, len(cands))
	for _, c := range cands {
		if c.doc.IsDetached() || e.verifyDocumentOrigin(c.origin, c.absPath) != nil {
			e.evictDriftedDocument(c.absPath, c.doc, c.origin, c.ver)
			continue
		}
		refs = append(refs, openDocRef{absPath: c.absPath, doc: c.doc})
	}
	return refs
}

// DirtyFilesInDir returns metadata for all open in-memory documents under dir
// that currently have unsaved modifications, sorted by relative path.
func (e *Engine) DirtyFilesInDir(dir string) []DirtyBufferInfo {
	targetDir, resolvedDir, hasResolved := e.normalizeTargetDir(dir)
	if targetDir == "" {
		return nil
	}
	refs := e.snapshotOpenDocRefs()
	var out []DirtyBufferInfo
	for _, ref := range refs {
		if !ref.doc.Buffer.Modified() {
			continue
		}
		rel, ok := relPathUnderTargetDir(targetDir, resolvedDir, hasResolved, ref.absPath)
		if !ok {
			continue
		}
		out = append(out, DirtyBufferInfo{
			AbsPath: ref.absPath,
			RelPath: rel,
			Version: ref.doc.Buffer.Version(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RelPath != out[j].RelPath {
			return out[i].RelPath < out[j].RelPath
		}
		return out[i].AbsPath < out[j].AbsPath
	})
	return out
}

// BufferVersionsInDir returns a snapshot of relPath -> Buffer.Version() for
// open workspace documents under dir.
func (e *Engine) BufferVersionsInDir(dir string) map[string]uint64 {
	targetDir, resolvedDir, hasResolved := e.normalizeTargetDir(dir)
	if targetDir == "" {
		return nil
	}
	refs := e.snapshotOpenDocRefs()
	out := make(map[string]uint64)
	for _, ref := range refs {
		rel, ok := relPathUnderTargetDir(targetDir, resolvedDir, hasResolved, ref.absPath)
		if !ok {
			continue
		}
		out[rel] = ref.doc.Buffer.Version()
	}
	return out
}

func (e *Engine) snapshotDirtyBuffersInDir(dir string) ([]DirtyBufferInfo, map[string][]byte) {
	infos, contents, _ := e.snapshotDirtyBuffersInDirWithWarnings(dir)
	return infos, contents
}

func (e *Engine) snapshotDirtyBuffersInDirWithWarnings(dir string) ([]DirtyBufferInfo, map[string][]byte, []string) {
	targetDir, resolvedDir, hasResolved := e.normalizeTargetDir(dir)
	if targetDir == "" {
		return nil, nil, nil
	}
	refs := e.snapshotOpenDocRefs()
	var infos []DirtyBufferInfo
	contents := make(map[string][]byte)
	var warnings []string
	for _, ref := range refs {
		if !ref.doc.Buffer.Modified() || ref.doc.Meta().BinaryFile {
			continue
		}
		rel, ok := relPathUnderTargetDir(targetDir, resolvedDir, hasResolved, ref.absPath)
		if !ok {
			continue
		}
		snap := ref.doc.Buffer.Snapshot()
		var buf bytes.Buffer
		if _, err := snap.WriteTo(&buf); err != nil {
			warnings = append(warnings, fmt.Sprintf("读取未保存缓冲区 %s 失败: %v", rel, err))
			continue
		}
		infos = append(infos, DirtyBufferInfo{
			AbsPath: ref.absPath,
			RelPath: rel,
			Version: snap.Version(),
		})
		contents[rel] = buf.Bytes()
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].RelPath != infos[j].RelPath {
			return infos[i].RelPath < infos[j].RelPath
		}
		return infos[i].AbsPath < infos[j].AbsPath
	})
	return infos, contents, warnings
}

// DirtyBufferContentsInDir returns relPath -> current in-memory buffer text
// for all unsaved open documents under dir.
func (e *Engine) DirtyBufferContentsInDir(dir string) map[string][]byte {
	_, contents := e.snapshotDirtyBuffersInDir(dir)
	return contents
}

func applyDirtyMetadata(rep *gotools.TestReport, mode string, dirty []DirtyBufferInfo, allVersions map[string]uint64) {
	if rep == nil {
		return
	}
	rep.VerifyMode = mode
	if len(dirty) == 0 {
		rep.DirtyBuffers = nil
	} else {
		paths := make([]string, 0, len(dirty))
		for _, d := range dirty {
			paths = append(paths, d.RelPath)
		}
		rep.DirtyBuffers = paths
	}
	if len(allVersions) > 0 {
		versions := make(map[string]uint64, len(allVersions))
		for k, v := range allVersions {
			versions[k] = v
		}
		rep.BufferVersions = versions
	} else if len(dirty) > 0 {
		versions := make(map[string]uint64, len(dirty))
		for _, d := range dirty {
			versions[d.RelPath] = d.Version
		}
		rep.BufferVersions = versions
	} else {
		rep.BufferVersions = nil
	}
}

func bufferVersionMapsEqual(a, b map[string]uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || vb != va {
			return false
		}
	}
	return true
}

func dirtyBufferListsEqual(a, b []DirtyBufferInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RelPath != b[i].RelPath || a[i].Version != b[i].Version {
			return false
		}
	}
	return true
}

func mergeDirtyBufferInfos(pre, post []DirtyBufferInfo) []DirtyBufferInfo {
	if len(pre) == 0 && len(post) == 0 {
		return nil
	}
	byRel := make(map[string]DirtyBufferInfo, len(pre)+len(post))
	for _, d := range pre {
		byRel[d.RelPath] = d
	}
	for _, d := range post {
		byRel[d.RelPath] = d
	}
	out := make([]DirtyBufferInfo, 0, len(byRel))
	for _, d := range byRel {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RelPath != out[j].RelPath {
			return out[i].RelPath < out[j].RelPath
		}
		return out[i].AbsPath < out[j].AbsPath
	})
	return out
}

// RunTests executes `go test -json` in the resolved workspace root (supporting
// req.Root or "<rootName>/<pkg>" prefixes in multi-root mode) and caches the report.
func (e *Engine) RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error) {
	if isEmptyEnginePath(req.Package) && len(req.Packages) > 0 {
		var (
			target WorkspaceRoot
			err    error
		)
		resolvedPkgs := make([]string, 0, len(req.Packages))
		for i, rawPkg := range req.Packages {
			if i == 0 {
				var localPkg string
				target, localPkg, err = e.ResolveRootAndPackage(req.Root, rawPkg)
				if err != nil {
					return nil, err
				}
				resolvedPkgs = append(resolvedPkgs, localPkg)
			} else {
				localPkg, pErr := resolvePkgInTargetRoot(target, rawPkg)
				if pErr != nil {
					return nil, pErr
				}
				resolvedPkgs = append(resolvedPkgs, localPkg)
			}
		}
		req.Root = ""
		req.Packages = resolvedPkgs
		return e.RunTestsInRoot(ctx, target.Dir, req)
	}
	target, localPkg, err := e.ResolveRootAndPackage(req.Root, req.Package)
	if err != nil {
		return nil, err
	}
	req.Root = ""
	req.Package = localPkg
	return e.RunTestsInRoot(ctx, target.Dir, req)
}

// RunTestsInRoot executes `go test -json` in rootDir (falling back to primary rootDir) and caches the report.
func (e *Engine) RunTestsInRoot(ctx context.Context, rootDir string, req gotools.TestRequest) (*gotools.TestReport, error) {
	targetDir := rootDir
	if isEmptyEnginePath(targetDir) && !isEmptyEnginePath(req.Root) {
		target, localPkg, err := e.ResolveRootAndPackage(req.Root, req.Package)
		if err != nil {
			return nil, err
		}
		targetDir = target.Dir
		req.Root = ""
		req.Package = localPkg
	}
	if isEmptyEnginePath(targetDir) {
		targetDir = e.rootDir
	}
	normDir, resolvedDir, hasResolved := e.normalizeTargetDir(targetDir)
	execDir := normDir
	if hasResolved && resolvedDir != "" {
		execDir = resolvedDir
	}
	var dirPin engineDirIdentityPin
	if ctxPin, hasPin := testDirPinFromContext(ctx); hasPin {
		if err := ctxPin.verifyTarget(targetDir, execDir); err != nil {
			e.invalidateLastTestsIfDrifted()
			return buildDirDriftTestReport("disk", err), fmt.Errorf("verify test root %q: %w", targetDir, err)
		}
		dirPin = ctxPin
		if isEmptyEnginePath(dirPin.rawDir) && !isEmptyEnginePath(targetDir) {
			if reqInfo, statErr := os.Stat(targetDir); statErr == nil && reqInfo.IsDir() && os.SameFile(dirPin.startCanonInfo, reqInfo) {
				dirPin.rawDir = targetDir
				dirPin.startRawInfo = reqInfo
			}
		}
		if !dirPin.checkGitIdentity && hasEngineGitRepoMetadata(dirPin.startCanonPath) {
			if gitPin, gitErr := dirPin.withGitIdentity("", "", false, "", false); gitErr == nil {
				dirPin = gitPin
			}
		}
	} else {
		var err error
		dirPin, err = captureEngineExecutionPin(targetDir, execDir)
		if err != nil {
			return nil, fmt.Errorf("verify test root %q: %w", targetDir, err)
		}
	}
	if !req.ModReadonly && e.usesModReadonlyInDir(execDir) {
		req.ModReadonly = true
	}
	preVersions := e.BufferVersionsInDir(execDir)
	preDirty := e.DirtyFilesInDir(execDir)
	if preRunErr := dirPin.verify(); preRunErr != nil {
		e.invalidateLastTestsIfDrifted()
		return buildDirDriftTestReport("disk", preRunErr), preRunErr
	}
	runCtx := gotools.WithTestDirIdentityGuard(ctx, dirPin.verify)
	runCtx = dirPin.attachWatchTargets(runCtx)
	rep, err := gotools.RunTests(runCtx, execDir, req)
	postVersions := e.BufferVersionsInDir(execDir)
	postDirty := e.DirtyFilesInDir(execDir)
	postDirErr := dirPin.verify()
	if rep != nil {
		mergedDirty := mergeDirtyBufferInfos(preDirty, postDirty)
		applyDirtyMetadata(rep, "disk", mergedDirty, postVersions)
		if !maps.Equal(preVersions, postVersions) || !dirtyBufferListsEqual(preDirty, postDirty) || (len(postDirty) > 0 && len(preDirty) == 0) {
			rep.SnapshotIncomplete = true
			rep.SnapshotWarnings = append(rep.SnapshotWarnings, "测试执行期间 Live 缓冲区发生了未保存修改，结果已失效")
		}
		if postDirErr != nil {
			msg := fmt.Sprintf("测试执行期间目标物理目录已变更，结果已失效: %v", postDirErr)
			rep.SnapshotIncomplete = true
			if !slices.Contains(rep.SnapshotWarnings, msg) {
				rep.SnapshotWarnings = append(rep.SnapshotWarnings, msg)
			}
			if strings.TrimSpace(rep.BuildErr) == "" {
				rep.BuildErr = msg
			}
		}
	}
	if err != nil {
		if errors.Is(err, gotools.ErrDirIdentityDrifted) || postDirErr != nil {
			e.invalidateLastTestsIfDrifted()
		}
		return rep, err
	}
	if postDirErr != nil {
		e.invalidateLastTestsIfDrifted()
		if rep == nil {
			return nil, postDirErr
		}
		return rep, postDirErr
	}
	pinCopy := dirPin
	e.toolsMu.Lock()
	if cacheDriftErr := pinCopy.verify(); cacheDriftErr != nil {
		e.toolsMu.Unlock()
		e.invalidateLastTestsIfDrifted()
		if rep != nil {
			msg := fmt.Sprintf("测试执行期间目标物理目录已变更，结果已失效: %v", cacheDriftErr)
			rep.SnapshotIncomplete = true
			if !slices.Contains(rep.SnapshotWarnings, msg) {
				rep.SnapshotWarnings = append(rep.SnapshotWarnings, msg)
			}
			if strings.TrimSpace(rep.BuildErr) == "" {
				rep.BuildErr = msg
			}
		}
		return rep, cacheDriftErr
	}
	e.lastTests = rep
	e.lastTestsPin = &pinCopy
	e.toolsMu.Unlock()
	e.notifyChange()
	return rep, nil
}

// RunTestsInRootPackages executes `go test -json` in rootDir targeting the
// validated package arguments (defaulting to []string{"./..."} when empty).
func (e *Engine) RunTestsInRootPackages(ctx context.Context, rootDir string, pkgArgs []string, race bool) (*gotools.TestReport, error) {
	pkgs, err := gotools.NormalizeTestPackageArgs(pkgArgs)
	if err != nil {
		return nil, err
	}
	return e.RunTestsInRoot(ctx, rootDir, gotools.TestRequest{
		Packages: pkgs,
		Race:     race,
	})
}

// RunTestsInRootCommand parses a configured `go test` command string (preserving
// allowlisted flags and rejecting unsupported flags or shell syntax) and executes
// `go test -json` in rootDir against disk.
func (e *Engine) RunTestsInRootCommand(ctx context.Context, rootDir string, cmd string, race bool) (*gotools.TestReport, error) {
	flags, pkgs, cmdRace, err := gotools.ParseGoTestCommand(cmd)
	if err != nil {
		return nil, err
	}
	return e.RunTestsInRoot(ctx, rootDir, gotools.TestRequest{
		Packages:   pkgs,
		ExtraFlags: flags,
		Race:       race || cmdRace,
	})
}

var (
	maxTestSnapshotFiles     = 50000
	maxTestSnapshotFileBytes = int64(32 << 20)  // 32 MiB per non-Go file
	maxTestSnapshotTotal     = int64(512 << 20) // 512 MiB total snapshot cap
)

const maxSnapshotWarnings = 50

type snapshotWarningCollector struct {
	incomplete bool
	warnings   []string
	omitted    int
}

func (c *snapshotWarningCollector) add(msg string) {
	c.incomplete = true
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if len(c.warnings) < maxSnapshotWarnings {
		c.warnings = append(c.warnings, msg)
	} else {
		c.omitted++
	}
}

func (c *snapshotWarningCollector) addCritical(msg string) {
	c.incomplete = true
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	c.warnings = append(c.warnings, msg)
}

func (c *snapshotWarningCollector) finalize() (bool, []string) {
	if !c.incomplete {
		return false, nil
	}
	out := append([]string(nil), c.warnings...)
	if c.omitted > 0 {
		out = append(out, fmt.Sprintf("另有 %d 项临时快照完整性警告已省略", c.omitted))
	}
	return true, out
}

func formatSnapshotSize(n int64) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%d MiB", n/(1<<20))
	}
	if n >= 1<<10 {
		return fmt.Sprintf("%d KiB", n/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func buildIncompleteSnapshotErrorReport(dirty []DirtyBufferInfo, preVersions map[string]uint64, warn *snapshotWarningCollector, err error) *gotools.TestReport {
	incomplete, warnings := warn.finalize()
	rep := &gotools.TestReport{
		SnapshotIncomplete: incomplete,
		SnapshotWarnings:   warnings,
	}
	if err != nil {
		rep.BuildErr = err.Error()
		rep.ExitErr = err.Error()
	}
	applyDirtyMetadata(rep, "temp_snapshot", dirty, preVersions)
	return rep
}

func hasTestdataAncestor(relSlash string) bool {
	parts := strings.Split(relSlash, "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "testdata" {
			return true
		}
	}
	return false
}

func isEssentialGoSnapshotFile(name string) bool {
	return strings.HasSuffix(name, ".go") || name == "go.mod" || name == "go.sum" || name == "go.work" || name == "go.work.sum"
}

func copyWorkspaceForTestSnapshot(
	ctx context.Context,
	srcDir, dstDir string,
	skipRel map[string][]byte,
	initialFiles int,
	initialBytes int64,
	warn *snapshotWarningCollector,
) (int, int64, error) {
	copiedFiles := initialFiles
	copiedBytes := initialBytes
	copyBuf := make([]byte, 32*1024)

	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == srcDir {
				return walkErr
			}
			relErrPath := path
			if r, rErr := filepath.Rel(srcDir, path); rErr == nil {
				relErrPath = filepath.ToSlash(r)
			}
			warn.add(fmt.Sprintf("跳过无法遍历的路径 %s: %v", relErrPath, walkErr))
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			warn.add(fmt.Sprintf("跳过无法计算相对路径的文件 %s: %v", path, err))
			return nil
		}
		if rel == "." {
			return nil
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			warn.add(fmt.Sprintf("跳过超出快照根目录的路径 %s", path))
			return nil
		}
		if sameDirPath(path, dstDir) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			// Only VCS `.git` metadata outside `testdata` ancestors may be skipped
			// cleanly. Every other directory (including fixtures under `testdata/venv`,
			// `fixtures/venv`, `node_modules`, `dist`, etc.) is copied subject to the
			// per-file / total snapshot caps so temp snapshots never silently omit
			// non-Go test fixtures or embedded assets.
			if d.Name() == ".git" && !hasTestdataAncestor(relSlash) {
				return fs.SkipDir
			}
			if mkErr := os.MkdirAll(filepath.Join(dstDir, rel), 0o755); mkErr != nil {
				warn.add(fmt.Sprintf("创建快照目录 %s 失败: %v", relSlash, mkErr))
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			warn.add(fmt.Sprintf("跳过非常规文件或符号链接 %s (%s)", relSlash, d.Type().String()))
			return nil
		}
		if _, overridden := skipRel[relSlash]; overridden {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			warn.add(fmt.Sprintf("无法读取文件元信息 %s: %v", relSlash, err))
			return nil
		}
		essential := isEssentialGoSnapshotFile(d.Name())
		if info.Size() > maxTestSnapshotFileBytes && !essential {
			warn.add(fmt.Sprintf("跳过超大文件 %s (%s > %s 上限)", relSlash, formatSnapshotSize(info.Size()), formatSnapshotSize(maxTestSnapshotFileBytes)))
			return nil
		}
		if copiedFiles+1 > maxTestSnapshotFiles {
			limitErr := fmt.Errorf("workspace exceeds temp test snapshot file limit (%d)", maxTestSnapshotFiles)
			warn.addCritical(fmt.Sprintf("临时快照文件数超过上限 (%d)，停止复制于 %s", maxTestSnapshotFiles, relSlash))
			return limitErr
		}
		if copiedBytes+info.Size() > maxTestSnapshotTotal {
			limitErr := fmt.Errorf("workspace exceeds temp test snapshot size limit (%s)", formatSnapshotSize(maxTestSnapshotTotal))
			warn.addCritical(fmt.Sprintf("临时快照总大小超过上限 (%s)，停止复制于 %s", formatSnapshotSize(maxTestSnapshotTotal), relSlash))
			return limitErr
		}

		srcFile, err := os.Open(path)
		if err != nil {
			warn.add(fmt.Sprintf("跳过无法打开的文件 %s: %v", relSlash, err))
			return nil
		}

		dstPath := filepath.Join(dstDir, rel)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			_ = srcFile.Close()
			warn.add(fmt.Sprintf("创建目录 %s 失败: %v", relSlash, err))
			return nil
		}
		perm := (info.Mode().Perm() & 0o777) | 0o200
		if perm == 0o200 {
			perm = 0o644
		}
		dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			_ = srcFile.Close()
			warn.add(fmt.Sprintf("创建快照文件 %s 失败: %v", relSlash, err))
			return nil
		}

		remaining := maxTestSnapshotTotal - copiedBytes
		readCap := remaining
		if !essential && maxTestSnapshotFileBytes < readCap {
			readCap = maxTestSnapshotFileBytes
		}
		written, copyErr := io.CopyBuffer(dstFile, io.LimitReader(srcFile, readCap+1), copyBuf)
		closeSrcErr := srcFile.Close()
		closeDstErr := dstFile.Close()

		if copyErr != nil {
			_ = os.Remove(dstPath)
			warn.add(fmt.Sprintf("复制文件 %s 失败: %v", relSlash, copyErr))
			return nil
		}
		if closeSrcErr != nil {
			_ = os.Remove(dstPath)
			warn.add(fmt.Sprintf("关闭源文件 %s 失败: %v", relSlash, closeSrcErr))
			return nil
		}
		if closeDstErr != nil {
			_ = os.Remove(dstPath)
			warn.add(fmt.Sprintf("写入快照文件 %s 失败: %v", relSlash, closeDstErr))
			return nil
		}
		if written > readCap {
			_ = os.Remove(dstPath)
			if !essential && written > maxTestSnapshotFileBytes {
				warn.add(fmt.Sprintf("跳过超大文件 %s (> %s 上限)", relSlash, formatSnapshotSize(maxTestSnapshotFileBytes)))
				return nil
			}
			limitErr := fmt.Errorf("workspace exceeds temp test snapshot size limit (%s)", formatSnapshotSize(maxTestSnapshotTotal))
			warn.addCritical(fmt.Sprintf("临时快照总大小超过上限 (%s)，停止复制于 %s", formatSnapshotSize(maxTestSnapshotTotal), relSlash))
			return limitErr
		}

		copiedFiles++
		copiedBytes += written
		return nil
	})
	return copiedFiles, copiedBytes, err
}

// RunTestsWithTempSnapshot copies rootDir into a temporary directory, overlays
// any unsaved in-memory buffers without modifying real files on disk, runs
// `go test -json` inside the snapshot, and cleans up the snapshot on return.
func (e *Engine) RunTestsWithTempSnapshot(ctx context.Context, rootDir string, req gotools.TestRequest) (*gotools.TestReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetDir := rootDir
	if isEmptyEnginePath(targetDir) && !isEmptyEnginePath(req.Root) {
		target, localPkg, err := e.ResolveRootAndPackage(req.Root, req.Package)
		if err != nil {
			return nil, err
		}
		targetDir = target.Dir
		req.Root = ""
		req.Package = localPkg
	}
	if isEmptyEnginePath(targetDir) {
		targetDir = e.rootDir
	}

	if len(req.Packages) > 0 {
		pkgs, err := gotools.NormalizeTestPackageArgs(req.Packages)
		if err != nil {
			return nil, err
		}
		req.Packages = pkgs
	} else if strings.TrimSpace(req.Package) != "" {
		pkg, err := gotools.ValidateTestPackageArg(req.Package)
		if err != nil {
			return nil, err
		}
		req.Package = pkg
	}
	if len(req.ExtraFlags) > 0 {
		extraFlags, extraRace, err := gotools.ValidateTestExtraFlags(req.ExtraFlags)
		if err != nil {
			return nil, err
		}
		req.ExtraFlags = extraFlags
		if extraRace {
			req.Race = true
		}
	}

	normDir, resolvedDir, hasResolved := e.normalizeTargetDir(targetDir)
	walkDir := normDir
	if hasResolved && resolvedDir != "" {
		walkDir = resolvedDir
	}
	var dirPin engineDirIdentityPin
	if ctxPin, hasPin := testDirPinFromContext(ctx); hasPin {
		if err := ctxPin.verifyTarget(targetDir, walkDir); err != nil {
			e.invalidateLastTestsIfDrifted()
			return buildDirDriftTestReport("temp_snapshot", err), fmt.Errorf("verify temp test snapshot root %s: %w", targetDir, err)
		}
		dirPin = ctxPin
		if isEmptyEnginePath(dirPin.rawDir) && !isEmptyEnginePath(targetDir) {
			if reqInfo, statErr := os.Stat(targetDir); statErr == nil && reqInfo.IsDir() && os.SameFile(dirPin.startCanonInfo, reqInfo) {
				dirPin.rawDir = targetDir
				dirPin.startRawInfo = reqInfo
			}
		}
		if !dirPin.checkGitIdentity && hasEngineGitRepoMetadata(dirPin.startCanonPath) {
			if gitPin, gitErr := dirPin.withGitIdentity("", "", false, "", false); gitErr == nil {
				dirPin = gitPin
			}
		}
	} else {
		var statErr error
		dirPin, statErr = captureEngineExecutionPin(targetDir, walkDir)
		if statErr != nil {
			return nil, fmt.Errorf("stat temp test snapshot root %s: %w", targetDir, statErr)
		}
	}

	if !req.ModReadonly && e.usesModReadonlyInDir(walkDir) {
		req.ModReadonly = true
	}

	var warn snapshotWarningCollector
	preVersions := e.BufferVersionsInDir(walkDir)
	dirtyInfos, dirtyContents, dirtySnapWarnings := e.snapshotDirtyBuffersInDirWithWarnings(walkDir)
	for _, w := range dirtySnapWarnings {
		warn.add(w)
	}
	midRunChanged := false
	for _, d := range dirtyInfos {
		if v, ok := preVersions[d.RelPath]; !ok || v != d.Version {
			midRunChanged = true
			break
		}
	}

	overlayKeys := make([]string, 0, len(dirtyContents))
	for rel := range dirtyContents {
		overlayKeys = append(overlayKeys, rel)
	}
	sort.Strings(overlayKeys)

	validOverlayKeys := make([]string, 0, len(overlayKeys))
	validOverlayMap := make(map[string][]byte, len(overlayKeys))
	var overlayFiles int
	var overlayBytes int64
	for _, relSlash := range overlayKeys {
		cleanRel := filepath.Clean(filepath.FromSlash(relSlash))
		if cleanRel == "." || cleanRel == ".." || filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
			warn.add(fmt.Sprintf("跳过非法相对路径的未保存缓冲区 %s", relSlash))
			continue
		}
		data := dirtyContents[relSlash]
		if overlayFiles+1 > maxTestSnapshotFiles {
			limitErr := fmt.Errorf("workspace exceeds temp test snapshot file limit (%d)", maxTestSnapshotFiles)
			warn.addCritical(fmt.Sprintf("未保存缓冲区数量超过临时快照上限 (%d): %s", maxTestSnapshotFiles, relSlash))
			return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, limitErr), limitErr
		}
		if overlayBytes+int64(len(data)) > maxTestSnapshotTotal {
			limitErr := fmt.Errorf("workspace exceeds temp test snapshot size limit (%s)", formatSnapshotSize(maxTestSnapshotTotal))
			warn.addCritical(fmt.Sprintf("未保存缓冲区大小超过临时快照上限 (%s): %s", formatSnapshotSize(maxTestSnapshotTotal), relSlash))
			return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, limitErr), limitErr
		}
		overlayFiles++
		overlayBytes += int64(len(data))
		validOverlayKeys = append(validOverlayKeys, relSlash)
		validOverlayMap[relSlash] = data
	}

	if preCopyErr := dirPin.verify(); preCopyErr != nil {
		warn.addCritical(fmt.Sprintf("临时快照复制前目标物理目录已变更，已中止测试: %v", preCopyErr))
		e.invalidateLastTestsIfDrifted()
		return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, preCopyErr), preCopyErr
	}

	snapDir, err := os.MkdirTemp("", "gode-test-snap-*")
	if err != nil {
		return nil, fmt.Errorf("create temp test snapshot: %w", err)
	}
	defer os.RemoveAll(snapDir)

	if _, _, err := copyWorkspaceForTestSnapshot(ctx, walkDir, snapDir, validOverlayMap, overlayFiles, overlayBytes, &warn); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		warn.addCritical(err.Error())
		return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, err), err
	}

	for _, relSlash := range validOverlayKeys {
		cleanRel := filepath.Clean(filepath.FromSlash(relSlash))
		dstPath := filepath.Join(snapDir, cleanRel)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			wrapErr := fmt.Errorf("prepare snapshot dir for %s: %w", relSlash, err)
			warn.addCritical(wrapErr.Error())
			return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, wrapErr), wrapErr
		}
		if err := os.WriteFile(dstPath, validOverlayMap[relSlash], 0o644); err != nil {
			wrapErr := fmt.Errorf("overlay dirty buffer %s: %w", relSlash, err)
			warn.addCritical(wrapErr.Error())
			return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, wrapErr), wrapErr
		}
	}

	if copyDirErr := dirPin.verify(); copyDirErr != nil {
		warn.addCritical(fmt.Sprintf("临时快照复制期间目标物理目录已变更，结果已失效: %v", copyDirErr))
		e.invalidateLastTestsIfDrifted()
		return buildIncompleteSnapshotErrorReport(dirtyInfos, preVersions, &warn, copyDirErr), copyDirErr
	}

	runCtx := gotools.WithTestDirIdentityGuard(ctx, dirPin.verify)
	runCtx = dirPin.attachWatchTargets(runCtx)
	rep, err := gotools.RunTests(runCtx, snapDir, req)
	postVersions := e.BufferVersionsInDir(walkDir)
	postDirty := e.DirtyFilesInDir(walkDir)
	if midRunChanged || !bufferVersionMapsEqual(preVersions, postVersions) || !dirtyBufferListsEqual(dirtyInfos, postDirty) {
		warn.addCritical("缓冲区在临时快照验证期间发生了变更")
	}
	postDirErr := dirPin.verify()
	var postDirMsg string
	if postDirErr != nil {
		postDirMsg = fmt.Sprintf("测试执行期间目标物理目录已变更，结果已失效: %v", postDirErr)
		warn.addCritical(postDirMsg)
	}
	if err != nil && errors.Is(err, gotools.ErrDirIdentityDrifted) {
		warn.addCritical(err.Error())
	}
	incomplete, warnings := warn.finalize()
	if rep != nil {
		applyDirtyMetadata(rep, "temp_snapshot", dirtyInfos, preVersions)
		if incomplete {
			rep.SnapshotIncomplete = true
			for _, w := range warnings {
				if !slices.Contains(rep.SnapshotWarnings, w) {
					rep.SnapshotWarnings = append(rep.SnapshotWarnings, w)
				}
			}
		}
		if postDirErr != nil && strings.TrimSpace(rep.BuildErr) == "" {
			rep.BuildErr = postDirMsg
		}
	}
	if err != nil {
		if errors.Is(err, gotools.ErrDirIdentityDrifted) || postDirErr != nil {
			e.invalidateLastTestsIfDrifted()
		}
		return rep, err
	}
	if postDirErr != nil {
		e.invalidateLastTestsIfDrifted()
		if rep == nil {
			return nil, postDirErr
		}
		return rep, postDirErr
	}
	pinCopy := dirPin
	e.toolsMu.Lock()
	if cacheDriftErr := pinCopy.verify(); cacheDriftErr != nil {
		e.toolsMu.Unlock()
		e.invalidateLastTestsIfDrifted()
		if rep != nil {
			msg := fmt.Sprintf("测试执行期间目标物理目录已变更，结果已失效: %v", cacheDriftErr)
			rep.SnapshotIncomplete = true
			if !slices.Contains(rep.SnapshotWarnings, msg) {
				rep.SnapshotWarnings = append(rep.SnapshotWarnings, msg)
			}
			if strings.TrimSpace(rep.BuildErr) == "" {
				rep.BuildErr = msg
			}
		}
		return rep, cacheDriftErr
	}
	e.lastTests = rep
	e.lastTestsPin = &pinCopy
	e.toolsMu.Unlock()
	e.notifyChange()
	return rep, nil
}

// RunTestsWithTempSnapshotPackages copies rootDir into a temporary snapshot,
// overlays dirty buffers, and runs `go test -json` targeting the validated
// package arguments (defaulting to []string{"./..."} when empty).
func (e *Engine) RunTestsWithTempSnapshotPackages(ctx context.Context, rootDir string, pkgArgs []string, race bool) (*gotools.TestReport, error) {
	pkgs, err := gotools.NormalizeTestPackageArgs(pkgArgs)
	if err != nil {
		return nil, err
	}
	return e.RunTestsWithTempSnapshot(ctx, rootDir, gotools.TestRequest{
		Packages: pkgs,
		Race:     race,
	})
}

// RunTestsWithTempSnapshotCommand parses a configured `go test` command string
// (preserving allowlisted flags and rejecting unsupported flags or shell syntax),
// copies rootDir into a temporary snapshot with dirty-buffer overlays, and runs
// `go test -json` inside the snapshot.
func (e *Engine) RunTestsWithTempSnapshotCommand(ctx context.Context, rootDir string, cmd string, race bool) (*gotools.TestReport, error) {
	flags, pkgs, cmdRace, err := gotools.ParseGoTestCommand(cmd)
	if err != nil {
		return nil, err
	}
	return e.RunTestsWithTempSnapshot(ctx, rootDir, gotools.TestRequest{
		Packages:   pkgs,
		ExtraFlags: flags,
		Race:       race || cmdRace,
	})
}

// LastTestReport returns the most recent test run report if its pinned physical
// directory identity is still valid; if the underlying physical directory has
// drifted, the stale cached report is cleared and nil is returned.
func (e *Engine) LastTestReport() *gotools.TestReport {
	e.toolsMu.RLock()
	rep := e.lastTests
	pin := e.lastTestsPin
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()
	if rep == nil {
		return nil
	}
	checkPin := pin
	if checkPin == nil {
		checkPin = rootPin
	}
	if checkPin != nil && checkPin.verify() != nil {
		e.toolsMu.Lock()
		if e.lastTests == rep && e.lastTestsPin == pin {
			e.lastTests = nil
			e.lastTestsPin = nil
		}
		e.toolsMu.Unlock()
		return nil
	}
	return rep
}

// SetLastTestReport stores rep as the cached test report and notifies observers,
// refusing to cache (and invalidating any existing cache) if the workspace
// physical directory identity has drifted.
func (e *Engine) SetLastTestReport(rep *gotools.TestReport) {
	if rep == nil {
		e.InvalidateLastTestReport()
		return
	}
	e.toolsMu.RLock()
	curRep := e.lastTests
	curPin := e.lastTestsPin
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()

	var pinToUse *engineDirIdentityPin
	if curRep == rep && curPin != nil {
		pinToUse = curPin
	} else if curPin != nil && curPin.verify() != nil {
		if rootPin != nil && rootPin.verify() != nil {
			e.InvalidateLastTestReport()
			return
		}
		pinToUse = rootPin
	} else if rootPin != nil {
		pinToUse = rootPin
	}
	if pinToUse != nil && pinToUse.verify() != nil {
		e.InvalidateLastTestReport()
		return
	}
	var pinCopy *engineDirIdentityPin
	if pinToUse != nil {
		p := *pinToUse
		if !p.checkGitIdentity && hasEngineGitRepoMetadata(p.startCanonPath) {
			if gitPin, gitErr := p.withGitIdentity("", "", false, "", false); gitErr == nil {
				p = gitPin
			}
		}
		pinCopy = &p
	}
	e.toolsMu.Lock()
	if pinCopy != nil && pinCopy.verify() != nil {
		e.lastTests = nil
		e.lastTestsPin = nil
		e.toolsMu.Unlock()
		e.notifyChange()
		return
	}
	e.lastTests = rep
	e.lastTestsPin = pinCopy
	e.toolsMu.Unlock()
	e.notifyChange()
}

// SetLastTestReportWithExecutionIdentity verifies id (including physical dir,
// .git metadata, worktree instance, branch, and frozen detached HEAD OID)
// before storing rep in the test cache. If id has already drifted, it clears
// the cached report and returns false.
func (e *Engine) SetLastTestReportWithExecutionIdentity(rep *gotools.TestReport, id gitidentity.GitExecutionIdentity) bool {
	if rep == nil {
		e.InvalidateLastTestReport()
		return true
	}
	if !id.Active() {
		e.InvalidateLastTestReport()
		return false
	}
	pin := enginePinFromExecutionIdentity(id)
	if pin.verify() != nil {
		e.InvalidateLastTestReport()
		return false
	}
	if !pin.checkGitIdentity && hasEngineGitRepoMetadata(pin.startCanonPath) {
		gitPin, gitErr := pin.withGitIdentity("", "", false, "", false)
		if gitErr != nil {
			e.InvalidateLastTestReport()
			return false
		}
		pin = gitPin
	}
	pinCopy := pin
	e.toolsMu.Lock()
	if pinCopy.verify() != nil {
		e.lastTests = nil
		e.lastTestsPin = nil
		e.toolsMu.Unlock()
		e.notifyChange()
		return false
	}
	e.lastTests = rep
	e.lastTestsPin = &pinCopy
	e.toolsMu.Unlock()
	e.notifyChange()
	return true
}

// SetLastTestReportWithGitPin verifies both the pre-captured physical directory
// identity and the Git directory/branch/detached/worktree-instance identity
// before storing rep in the test cache. If the pin has already drifted, it
// clears the cached report and returns false. Subsequent LastTestReport() calls
// re-verify both physical directory and Git branch/worktree/detached-OID
// identity and clear the cache on drift.
func (e *Engine) SetLastTestReportWithGitPin(
	rep *gotools.TestReport,
	rawDir, canonDir string,
	rawInfo, canonInfo os.FileInfo,
	gitDir, expectedBranch string,
	expectedDetached bool,
	wtInstanceID string,
) bool {
	if rep == nil {
		e.InvalidateLastTestReport()
		return true
	}
	if canonInfo == nil || isEmptyEnginePath(canonDir) {
		e.InvalidateLastTestReport()
		return false
	}
	phys := gitidentity.BuildPhysicalFromInfo(rawDir, canonDir, rawInfo, canonInfo)
	pin := enginePinFromExecutionIdentity(phys)
	if pin.verify() != nil {
		e.InvalidateLastTestReport()
		return false
	}
	wantGit := !isEmptyEnginePath(gitDir) || strings.TrimSpace(expectedBranch) != "" || expectedDetached || strings.TrimSpace(wtInstanceID) != ""
	if wantGit {
		gitPin, gitErr := pin.withGitIdentity(gitDir, expectedBranch, expectedDetached, wtInstanceID, false)
		if gitErr != nil {
			e.InvalidateLastTestReport()
			return false
		}
		pin = gitPin
	} else if hasEngineGitRepoMetadata(pin.startCanonPath) {
		gitPin, gitErr := pin.withGitIdentity("", "", false, "", false)
		if gitErr != nil {
			e.InvalidateLastTestReport()
			return false
		}
		pin = gitPin
	}
	return e.SetLastTestReportWithExecutionIdentity(rep, pin.normalizedExecID())
}

// SetLastTestReportWithPin verifies the pre-captured physical directory pin
// (and automatically pins Git branch/HEAD identity when canonDir is a Git repo)
// before storing rep in the test cache. If the pin has already drifted, it
// clears the cached report and returns false.
func (e *Engine) SetLastTestReportWithPin(rep *gotools.TestReport, rawDir, canonDir string, rawInfo, canonInfo os.FileInfo) bool {
	return e.SetLastTestReportWithGitPin(rep, rawDir, canonDir, rawInfo, canonInfo, "", "", false, "")
}

// SetLastTestsWithPin is an alias for SetLastTestReportWithPin.
func (e *Engine) SetLastTestsWithPin(rep *gotools.TestReport, rawDir, canonDir string, rawInfo, canonInfo os.FileInfo) bool {
	return e.SetLastTestReportWithPin(rep, rawDir, canonDir, rawInfo, canonInfo)
}

// InvalidateLastTestReport clears the cached test report and notifies observers.
func (e *Engine) InvalidateLastTestReport() {
	e.toolsMu.Lock()
	changed := e.lastTests != nil || e.lastTestsPin != nil
	e.lastTests = nil
	e.lastTestsPin = nil
	e.toolsMu.Unlock()
	if changed {
		e.notifyChange()
	}
}

// InvalidateLastTests is an alias for InvalidateLastTestReport.
func (e *Engine) InvalidateLastTests() {
	e.InvalidateLastTestReport()
}

// RunProfile captures a CPU/Mem pprof report in the resolved workspace root
// with physical directory & Git identity pinning, kernel event watching, and
// process-group cleanup, caching the report only if the pin remains valid.
func (e *Engine) RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target, localPkg, err := e.ResolveRootAndPackage(req.Root, req.Package)
	if err != nil {
		return nil, err
	}
	req.Root = ""
	req.Package = localPkg

	normDir, resolvedDir, hasResolved := e.normalizeTargetDir(target.Dir)
	execDir := normDir
	if hasResolved && resolvedDir != "" {
		execDir = resolvedDir
	}

	var dirPin engineDirIdentityPin
	if ctxPin, hasPin := testDirPinFromContext(ctx); hasPin {
		if err := ctxPin.verifyTarget(target.Dir, execDir); err != nil {
			e.invalidateLastProfileIfDrifted()
			return nil, fmt.Errorf("verify profile root %q: %w", target.Dir, err)
		}
		dirPin = ctxPin
		if isEmptyEnginePath(dirPin.rawDir) && !isEmptyEnginePath(target.Dir) {
			if reqInfo, statErr := os.Stat(target.Dir); statErr == nil && reqInfo.IsDir() && os.SameFile(dirPin.startCanonInfo, reqInfo) {
				dirPin.rawDir = target.Dir
				dirPin.startRawInfo = reqInfo
			}
		}
		if !dirPin.checkGitIdentity && hasEngineGitRepoMetadata(dirPin.startCanonPath) {
			if gitPin, gitErr := dirPin.withGitIdentity("", "", false, "", false); gitErr == nil {
				dirPin = gitPin
			}
		}
	} else {
		var pinErr error
		dirPin, pinErr = captureEngineExecutionPin(target.Dir, execDir)
		if pinErr != nil {
			return nil, fmt.Errorf("verify profile root %q: %w", target.Dir, pinErr)
		}
	}
	if preErr := dirPin.verify(); preErr != nil {
		e.invalidateLastProfileIfDrifted()
		return nil, preErr
	}
	if !req.ModReadonly && e.usesModReadonlyInDir(execDir) {
		req.ModReadonly = true
	}

	runCtx := gotools.WithTestDirIdentityGuard(ctx, dirPin.verify)
	runCtx = dirPin.attachWatchTargets(runCtx)
	rep, err := gotools.RunProfile(runCtx, execDir, req)
	postDirErr := dirPin.verify()
	if err != nil {
		if errors.Is(err, gotools.ErrDirIdentityDrifted) || postDirErr != nil {
			e.invalidateLastProfileIfDrifted()
			if postDirErr != nil && !errors.Is(err, gotools.ErrDirIdentityDrifted) {
				return nil, fmt.Errorf("%w: %v", postDirErr, err)
			}
		}
		return nil, err
	}
	if postDirErr != nil {
		e.invalidateLastProfileIfDrifted()
		if rep != nil && rep.ProfilePath != "" && strings.TrimSpace(req.URL) == "" {
			_ = os.Remove(rep.ProfilePath)
		}
		return nil, postDirErr
	}

	pinCopy := dirPin
	e.toolsMu.Lock()
	if cacheDriftErr := pinCopy.verify(); cacheDriftErr != nil {
		e.toolsMu.Unlock()
		e.invalidateLastProfileIfDrifted()
		if rep != nil && rep.ProfilePath != "" && strings.TrimSpace(req.URL) == "" {
			_ = os.Remove(rep.ProfilePath)
		}
		return nil, cacheDriftErr
	}
	e.lastProfile = rep
	e.lastProfilePin = &pinCopy
	e.appendProfileHistoryWithPinLocked(rep, &pinCopy)
	e.toolsMu.Unlock()
	e.notifyChange()
	return rep, nil
}

func profileReportFileValid(rep *gotools.ProfileReport) bool {
	if rep == nil {
		return false
	}
	p := rep.ProfilePath
	if p == "" {
		return true
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return true
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}

// LastProfileReport returns the most recent pprof hotspot report if its pinned
// physical directory, Git identity, and backing snapshot file are still valid;
// on drift or missing snapshot file, the stale cached report is cleared and nil
// is returned.
func (e *Engine) LastProfileReport() *gotools.ProfileReport {
	e.toolsMu.RLock()
	rep := e.lastProfile
	pin := e.lastProfilePin
	rootPin := e.rootDirPin
	e.toolsMu.RUnlock()
	if rep == nil {
		return nil
	}
	checkPin := pin
	if checkPin == nil {
		checkPin = rootPin
	}
	if (checkPin != nil && checkPin.verify() != nil) || !profileReportFileValid(rep) {
		e.toolsMu.Lock()
		if e.lastProfile == rep && e.lastProfilePin == pin {
			e.lastProfile = nil
			e.lastProfilePin = nil
		}
		e.toolsMu.Unlock()
		return nil
	}
	return rep
}

// --- Helpers ---

func convertSymbols(in []lsp.DocumentSymbol) []SymbolInfo {
	out := make([]SymbolInfo, 0, len(in))
	for _, s := range in {
		out = append(out, SymbolInfo{
			Name:     s.Name,
			Kind:     lsp.SymbolKindName(s.Kind),
			Detail:   s.Detail,
			Line:     s.SelectionRange.Start.Line + 1,
			EndLine:  s.Range.End.Line + 1,
			Children: convertSymbols(s.Children),
		})
	}
	return out
}

const (
	closedLinePreviewLookahead    = 256
	closedLinePreviewMaxBytes     = 16 << 20 // 16 MiB streaming scan cap for huge closed files
	closedLinePreviewMaxLineLen   = 4096
	closedLinePreviewEOFKeyPrefix = "\x00eof\x00"
)

func readLinePreview(absPath string, zeroLine int) string {
	if zeroLine < 0 || isEmptyEnginePath(absPath) {
		return ""
	}
	lines, _ := readClosedFileLinesUpTo(safeCleanEnginePath(absPath), zeroLine+1)
	if zeroLine >= len(lines) {
		return ""
	}
	return strings.TrimSpace(strings.TrimRight(lines[zeroLine], "\r"))
}

func (e *Engine) readLinePreviewCached(cache map[string][]string, absPath string, zeroLine int) string {
	raw, ok := e.readRawLineCached(cache, absPath, zeroLine)
	if !ok {
		return ""
	}
	return strings.TrimSpace(raw)
}

func (e *Engine) readRawLineCached(cache map[string][]string, absPath string, zeroLine int) (string, bool) {
	if zeroLine < 0 || isEmptyEnginePath(absPath) {
		return "", false
	}
	clean := safeCleanEnginePath(absPath)

	// Open documents: read ONLY the single target line from the rope snapshot.
	doc, isOpen := e.verifyCachedDocForPath(clean)
	if isOpen && doc != nil && doc.Buffer != nil {
		if doc.Meta().BinaryFile {
			return "", false
		}
		snap := doc.Buffer.Snapshot()
		if zeroLine >= snap.LineCount() {
			return "", false
		}
		return strings.TrimRight(snap.Line(zeroLine), "\r"), true
	}

	if cache != nil {
		if lines, ok := cache[clean]; ok {
			if zeroLine < len(lines) {
				return strings.TrimRight(lines[zeroLine], "\r"), true
			}
			if _, eof := cache[closedLinePreviewEOFKeyPrefix+clean]; eof {
				return "", false
			}
		}
	}

	targetLines := zeroLine + 1
	if cache != nil {
		prevLen := len(cache[clean])
		targetLines = max(zeroLine+closedLinePreviewLookahead, prevLen*2)
	}
	lines, eof := readClosedFileLinesUpTo(clean, targetLines)
	if cache != nil {
		cache[clean] = lines
		if eof {
			cache[closedLinePreviewEOFKeyPrefix+clean] = []string{}
		}
	}
	if zeroLine >= len(lines) {
		return "", false
	}
	return strings.TrimRight(lines[zeroLine], "\r"), true
}

func readClosedFileLinesUpTo(absPath string, maxLines int) ([]string, bool) {
	if maxLines <= 0 {
		return nil, false
	}
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		return nil, true
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, true
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 32*1024)
	if probeLen := int(min(info.Size(), int64(binaryProbeBytes))); probeLen > 0 {
		if probe, pErr := br.Peek(probeLen); len(probe) > 0 && (pErr == nil || errors.Is(pErr, io.EOF)) {
			if IsBinaryBytes(probe) {
				return nil, true
			}
		}
	}

	lines := make([]string, 0, min(maxLines, 64))
	var totalBytes int64
	for len(lines) < maxLines {
		var lineBuf strings.Builder
		var lineBytes int64
		hitEOF := false
		for {
			frag, rErr := br.ReadSlice('\n')
			totalBytes += int64(len(frag))
			lineBytes += int64(len(frag))
			if lineBuf.Len() < closedLinePreviewMaxLineLen && len(frag) > 0 {
				rem := closedLinePreviewMaxLineLen - lineBuf.Len()
				if len(frag) <= rem {
					lineBuf.Write(frag)
				} else {
					cut := rem
					for cut > 0 && cut < len(frag) && !utf8.RuneStart(frag[cut]) {
						cut--
					}
					lineBuf.Write(frag[:cut])
				}
			}
			if rErr == nil {
				break
			}
			if errors.Is(rErr, bufio.ErrBufferFull) {
				if totalBytes >= closedLinePreviewMaxBytes {
					lines = append(lines, strings.TrimRight(lineBuf.String(), "\r\n"))
					return lines, true
				}
				continue
			}
			if errors.Is(rErr, io.EOF) {
				hitEOF = true
				break
			}
			return lines, true
		}
		if hitEOF && lineBytes == 0 {
			return lines, true
		}
		lines = append(lines, strings.TrimRight(lineBuf.String(), "\r\n"))
		if hitEOF {
			return lines, true
		}
		if totalBytes >= closedLinePreviewMaxBytes {
			return lines, true
		}
	}
	return lines, false
}

func isIgnoredBinaryExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".exe", ".dll", ".so", ".dylib", ".a", ".o", ".zip", ".tar", ".gz", ".ico", ".pdf", ".wasm", ".db", ".sqlite":
		return true
	default:
		return false
	}
}

func formatIndentForLanguage(langID string) (tabSize int, insertSpaces bool) {
	switch langID {
	case "go", "go.mod", "go.work":
		return 4, false
	case "typescript", "typescriptreact", "javascript", "javascriptreact", "json", "yaml":
		return 2, true
	default:
		return 4, true
	}
}

func (e *Engine) detectLanguageIDForPath(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if ext != "" {
		e.lspMu.RLock()
		customLang := e.lspExtToLang[ext]
		e.lspMu.RUnlock()
		if customLang != "" {
			return customLang
		}
	}
	return detectBuiltinLanguageID(path)
}

func detectLanguageID(path string) string {
	return detectBuiltinLanguageID(path)
}

func detectBuiltinLanguageID(path string) string {
	base := strings.ToLower(filepath.Base(path))
	switch base {
	case "go.mod":
		return "go.mod"
	case "go.work":
		return "go.work"
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".rs":
		return "rust"
	case ".py", ".pyi":
		return "python"
	case ".java":
		return "java"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh":
		return "cpp"
	case ".swift":
		return "swift"
	case ".kt", ".kts":
		return "kotlin"
	case ".zig":
		return "zig"
	case ".proto":
		return "proto"
	case ".lua":
		return "lua"
	case ".json":
		return "json"
	case ".md":
		return "markdown"
	case ".yaml", ".yml":
		return "yaml"
	default:
		return "plaintext"
	}
}

func severityName(s lsp.DiagnosticSeverity) string {
	switch s {
	case lsp.SeverityError:
		return "error"
	case lsp.SeverityWarning:
		return "warning"
	case lsp.SeverityInformation:
		return "info"
	case lsp.SeverityHint:
		return "hint"
	default:
		return "info"
	}
}

func mapEditorSeverity(s lsp.DiagnosticSeverity) editor.Severity {
	switch s {
	case lsp.SeverityError:
		return editor.SeverityError
	case lsp.SeverityWarning:
		return editor.SeverityWarning
	case lsp.SeverityInformation:
		return editor.SeverityInfo
	default:
		return editor.SeverityHint
	}
}

func mapCompletionKind(k int) editor.CompletionKind {
	switch k {
	case 2:
		return editor.CompletionMethod
	case 3, 4:
		return editor.CompletionFunction
	case 5:
		return editor.CompletionField
	case 6:
		return editor.CompletionVariable
	case 7, 8, 22, 23, 25:
		return editor.CompletionType
	case 9:
		return editor.CompletionModule
	case 14:
		return editor.CompletionKeyword
	case 15:
		return editor.CompletionSnippet
	case 21:
		return editor.CompletionConstant
	default:
		return editor.CompletionText
	}
}

// lspPosToOffset converts an LSP (0-based line, UTF-16 code units) position to a
// UTF-8 byte offset inside buf.
func lspPosToOffset(buf *editor.Buffer, pos lsp.Position) int {
	if buf == nil {
		return 0
	}
	return lspPosToOffsetSnapshot(buf.Snapshot(), pos)
}

func lspPosToOffsetSnapshot(snap editor.Snapshot, pos lsp.Position) int {
	lineCount := snap.LineCount()
	if lineCount == 0 {
		return 0
	}
	line := max(0, min(pos.Line, lineCount-1))
	lineText := snap.Line(line)
	colBytes := utf16UnitsToByteCol(lineText, pos.Character)
	return snap.Offset(editor.Pos{Line: line, Col: colBytes})
}

// offsetToLSPPosSnapshot converts a UTF-8 byte offset inside snap into an LSP
// Position without racing concurrent edits on the live editor.Buffer.
func offsetToLSPPosSnapshot(snap editor.Snapshot, offset int) lsp.Position {
	n := snap.Len()
	if n == 0 || snap.LineCount() == 0 {
		return lsp.Position{}
	}
	p := snap.Pos(max(0, min(offset, n)))
	if p.Line < 0 || p.Line >= snap.LineCount() {
		return lsp.Position{}
	}
	lineText := snap.Line(p.Line)
	u16 := byteColToUTF16Units(lineText, p.Col)
	return lsp.Position{Line: p.Line, Character: u16}
}

// offsetToLSPPos converts a UTF-8 byte offset inside buf into an LSP Position.
func offsetToLSPPos(buf *editor.Buffer, offset int) lsp.Position {
	if buf == nil {
		return lsp.Position{}
	}
	return offsetToLSPPosSnapshot(buf.Snapshot(), offset)
}

func utf16UnitsToByteCol(line string, u16Col int) int {
	if u16Col <= 0 {
		return 0
	}
	units := 0
	byteIdx := 0
	for byteIdx < len(line) && units < u16Col {
		r, size := utf8.DecodeRuneInString(line[byteIdx:])
		if r == utf8.RuneError && size == 1 {
			units++
		} else {
			units += utf16.RuneLen(r)
		}
		byteIdx += size
	}
	return byteIdx
}

func byteColToUTF16Units(line string, byteCol int) int {
	if byteCol > len(line) {
		byteCol = len(line)
	}
	units := 0
	for i := 0; i < byteCol; {
		r, size := utf8.DecodeRuneInString(line[i:])
		if r == utf8.RuneError && size == 1 {
			units++
		} else {
			units += utf16.RuneLen(r)
		}
		i += size
	}
	return units
}
