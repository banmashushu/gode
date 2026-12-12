package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/deps"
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

	mu            sync.Mutex
	lspClient     *lsp.Client
	lspVersion    int
	lastSyncedVer uint64
}

// Meta returns size and large/binary flags for doc.
func (d *Document) Meta() FileMeta {
	if d == nil {
		return FileMeta{}
	}
	return FileMeta{
		SizeBytes:  d.SizeBytes,
		LargeFile:  d.LargeFile,
		BinaryFile: d.BinaryFile,
	}
}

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
	diags         map[string][]lsp.Diagnostic     // keyed by clean abs path
	compCache     map[string][]lsp.CompletionItem // keyed by clean abs path
	breakpoints   map[string]map[int]Breakpoint   // absPath -> 1-based line -> Breakpoint
	aiEdited      map[string]bool                 // absPath -> modified by AI agent
	aiBaselines   map[string]*FileSnapshot        // absPath -> pre-AI snapshot baseline for review/undo
	checkpoints   []*TurnCheckpoint               // chronological per-turn Pre-Turn Checkpoints
	activeTurnID  string
	checkpointSeq uint64
	activeFile    string
	cursorLine    int // 1-based
	cursorCol     int // 1-based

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

	toolsMu        sync.RWMutex
	lastTests      *gotools.TestReport
	lastProfile    *gotools.ProfileReport
	profileHistory []*gotools.ProfileReport
	benchHistory   []*gotools.BenchSnapshot
	formatterCfg   FormatterConfig

	postfixMu    sync.Mutex
	postfixCache map[string]postfixCacheEntry

	ifaceGutter ifaceGutterCache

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
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat workspace root: %w", err)
	}
	if !info.IsDir() {
		absRoot = filepath.Dir(absRoot)
	}
	absRoot = filepath.Clean(absRoot)
	if mode == "" {
		mode = "headless"
	}
	eng := &Engine{
		rootDir:              absRoot,
		roots:                []WorkspaceRoot{{Name: workspaceRootBaseName(absRoot), Dir: absRoot}},
		mode:                 mode,
		docs:                 make(map[string]*Document),
		diags:                make(map[string][]lsp.Diagnostic),
		compCache:            make(map[string][]lsp.CompletionItem),
		postfixCache:         make(map[string]postfixCacheEntry),
		breakpoints:          make(map[string]map[int]Breakpoint),
		aiEdited:             make(map[string]bool),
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
		slices.Equal(a.ScopedDirs, b.ScopedDirs)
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
	if strings.TrimSpace(rootDir) == "" {
		rootDir = e.rootDir
	}
	rootDir = filepath.Clean(rootDir)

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

	client, err := lsp.Start(ctx, cfg, rootDir, e.handleDiagnostics, e.lspClientStatusHandler(ent, gen))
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
	client.SetApplyEditHandler(func(edit lsp.WorkspaceEdit) error {
		_, applyErr := e.ApplyWorkspaceEdit(context.Background(), &edit)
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
		if d == nil || d.LargeFile || d.BinaryFile || d.VirtualURI != "" {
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
		e.syncDocToLSP(d)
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
	if doc == nil || doc.LargeFile || doc.BinaryFile || doc.VirtualURI != "" {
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
	if strings.TrimSpace(rootDir) == "" {
		rootDir = e.rootDir
	}
	rootDir = filepath.Clean(rootDir)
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
	path = strings.TrimSpace(path)
	if path == "" {
		return "", "", errors.New("path is empty")
	}
	if deps.IsZipURI(path) {
		archive, inner, ok := deps.ParseZipURI(path)
		if !ok || inner == "" {
			return "", "", fmt.Errorf("%w: %q", deps.ErrInvalidZipURI, path)
		}
		return deps.FormatZipURI(archive, inner), zipDisplayRelPath(archive, inner), nil
	}
	if filepath.IsAbs(path) {
		abs := filepath.Clean(path)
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
					abs = filepath.Clean(filepath.Join(r.Dir, filepath.FromSlash(rest)))
				}
				return abs, e.VirtualRelPath(abs), nil
			}
		}
	}
	abs := filepath.Clean(filepath.Join(e.rootDir, filepath.FromSlash(path)))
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

func (e *Engine) getOrOpenDocument(path string, deferLSP bool) (*Document, error) {
	if trimmed := strings.TrimSpace(path); deps.IsZipURI(trimmed) {
		return e.openZipDocument(trimmed)
	}
	abs, rel, err := e.ResolvePath(path)
	if err != nil {
		return nil, err
	}

	e.mu.RLock()
	if doc, ok := e.docs[abs]; ok {
		e.mu.RUnlock()
		return doc, nil
	}
	e.mu.RUnlock()

	meta, err := InspectFile(abs)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}

	var text string
	if !meta.BinaryFile {
		data, rErr := os.ReadFile(abs)
		if rErr != nil {
			return nil, fmt.Errorf("read %s: %w", rel, rErr)
		}
		meta.SizeBytes = int64(len(data))
		meta.LargeFile = IsLargeFile(meta.SizeBytes)
		if IsBinaryBytes(data) {
			meta.BinaryFile = true
		} else {
			text = string(data)
		}
	}

	orig := editor.NewBuffer(text)
	buf := editor.NewBuffer(text)
	if !meta.BinaryFile && !meta.LargeFile {
		if lang := EditorLanguageForText(filepath.Base(abs), text); lang != nil {
			orig.SetLanguage(lang)
			buf.SetLanguage(lang)
		}
	}

	doc := &Document{
		AbsPath:          abs,
		RelPath:          rel,
		URI:              lsp.PathToURI(abs),
		LanguageID:       e.detectLanguageIDForPath(abs),
		LargeFile:        meta.LargeFile,
		BinaryFile:       meta.BinaryFile,
		ExternalReadOnly: e.IsExternalPath(abs),
		SizeBytes:        meta.SizeBytes,
		Original:         orig,
		Buffer:           buf,
	}

	e.mu.Lock()
	if existing, ok := e.docs[abs]; ok {
		e.mu.Unlock()
		return existing, nil
	}
	e.docs[abs] = doc
	if e.activeFile == "" {
		e.activeFile = abs
		e.cursorLine = 1
		e.cursorCol = 1
	}
	e.mu.Unlock()

	if !deferLSP && !doc.LargeFile && !doc.BinaryFile {
		e.EnsureLSPForDoc(doc)
		e.syncDocToLSP(doc)
	}
	return doc, nil
}

// CloseDocument removes absPath from the open document cache and sends
// textDocument/didClose if an LSP client is attached for its language.
func (e *Engine) CloseDocument(absPath string) {
	trimmed := strings.TrimSpace(absPath)
	if trimmed == "" {
		return
	}
	var clean string
	if deps.IsZipURI(trimmed) {
		clean = cleanDocKey(trimmed)
	} else {
		clean = filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) {
			if resolved, _, err := e.ResolvePath(trimmed); err == nil {
				clean = resolved
			}
		}
	}

	e.mu.Lock()
	doc, ok := e.docs[clean]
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
	e.clearPostfixCache(clean)
	e.ifaceGutter.clearPath(clean)
	if !ok || doc == nil {
		return
	}
	if doc.VirtualURI != "" {
		return
	}

	doc.mu.Lock()
	client := doc.lspClient
	uri := doc.URI
	doc.lspClient = nil
	doc.mu.Unlock()

	if client == nil && !doc.LargeFile && !doc.BinaryFile {
		client = e.getLSPForDoc(doc)
	}
	if client != nil && uri != "" {
		_ = client.DidClose(uri)
	}
	e.maybeScheduleIdleLSPReapInRootWithTags(doc.LanguageID, e.RootDirForPath(doc.AbsPath), e.docLSPBuildTags(doc))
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
		if d := docByPath[p]; d != nil && !d.LargeFile && !d.BinaryFile && d.VirtualURI == "" {
			hotSet[p] = true
			if d.Buffer == nil || !d.Buffer.Modified() {
				cleanCount++
			}
		}
	}
	// Dirty buffers are always kept hot so unsaved diagnostics and completions stay live.
	for _, d := range docs {
		if !d.LargeFile && !d.BinaryFile && d.VirtualURI == "" && d.Buffer != nil && d.Buffer.Modified() {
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
		if d == nil || d.LargeFile || d.BinaryFile || d.VirtualURI != "" {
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
		if d := docByPath[p]; d != nil && !d.LargeFile && !d.BinaryFile && d.VirtualURI == "" {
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
		if d.LargeFile || d.BinaryFile || hotSet[d.AbsPath] {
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
		if !d.LargeFile && !d.BinaryFile && d.VirtualURI == "" {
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
		if d != nil && !d.LargeFile && !d.BinaryFile && d.VirtualURI == "" {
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
		if d != nil && !d.LargeFile && !d.BinaryFile && d.VirtualURI == "" &&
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

func (e *Engine) syncDocToLSP(doc *Document) {
	if doc == nil || doc.LargeFile || doc.BinaryFile || doc.VirtualURI != "" {
		return
	}
	if doc.Buffer != nil && int64(doc.Buffer.Len()) > MaxLSPFileBytes {
		doc.LargeFile = true
		return
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return
	}

	doc.mu.Lock()
	defer doc.mu.Unlock()

	ver := doc.Buffer.Version()
	if doc.lspClient != client {
		doc.lspVersion = 1
		doc.lastSyncedVer = ver
		doc.lspClient = client
		_ = client.DidOpen(doc.URI, doc.LanguageID, doc.lspVersion, doc.Buffer.String())
		return
	}
	if ver == doc.lastSyncedVer {
		return
	}
	doc.lspVersion++
	doc.lastSyncedVer = ver
	_ = client.DidChange(doc.URI, doc.lspVersion, doc.Buffer.String())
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
	if doc != nil && doc.Buffer != nil && doc.LanguageID == "go" && !doc.LargeFile && !doc.BinaryFile {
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
	client := e.getLSPForDoc(doc)
	if client == nil {
		return "", 0, 0, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	h, err := client.Hover(ctx, doc.URI, pos)
	if err != nil || h == nil {
		return "", 0, 0, err
	}
	txt := h.PlainText()
	if txt == "" {
		return "", 0, 0, nil
	}
	if h.Range != nil {
		start = lspPosToOffset(doc.Buffer, h.Range.Start)
		end = lspPosToOffset(doc.Buffer, h.Range.End)
	} else {
		start, end = offset, min(offset+1, doc.Buffer.Len())
	}
	return txt, start, end, nil
}

// DefinitionAtOffset queries gopls definition at a byte offset for Cmd+Click/F12.
func (e *Engine) DefinitionAtOffset(ctx context.Context, doc *Document, offset int) ([]LocationInfo, error) {
	pos := offsetToLSPPos(doc.Buffer, offset)
	return e.Definition(ctx, doc.AbsPath, pos.Line+1, pos.Character+1)
}

// ImplementationsAtOffset queries gopls implementations at a byte offset.
func (e *Engine) ImplementationsAtOffset(ctx context.Context, doc *Document, offset int) ([]LocationInfo, error) {
	pos := offsetToLSPPos(doc.Buffer, offset)
	return e.Implementations(ctx, doc.AbsPath, pos.Line+1, pos.Character+1)
}

// ImplementationChoicesAtOffset queries LSP implementations at offset, populates
// single-line code previews, and classifies each target as "interface" (parent
// interface), "test" (test/mock implementation), or "impl" (production impl).
func (e *Engine) ImplementationChoicesAtOffset(ctx context.Context, doc *Document, offset int) (*ImplChoicesResult, error) {
	pos := offsetToLSPPos(doc.Buffer, offset)
	line, col := pos.Line+1, pos.Character+1
	sym := wordAtOffset(doc.Buffer.String(), offset)

	locs, err := e.Implementations(ctx, doc.AbsPath, line, col)
	if err != nil {
		return nil, err
	}
	res := &ImplChoicesResult{Symbol: sym}
	if len(locs) == 0 {
		return res, nil
	}

	var impls, tests, ifaces []NavChoice
	seen := make(map[string]bool, len(locs))
	for _, loc := range locs {
		key := fmt.Sprintf("%s:%d:%d", filepath.Clean(loc.Path), loc.Line, loc.Col)
		if seen[key] {
			continue
		}
		seen[key] = true
		if strings.TrimSpace(loc.Preview) == "" {
			if txt := e.readFileTextForSearch(loc.Path); txt != "" && loc.Line >= 1 {
				lines := strings.Split(txt, "\n")
				if loc.Line-1 < len(lines) {
					loc.Preview = strings.TrimSpace(strings.TrimRight(lines[loc.Line-1], "\r"))
				}
			}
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

// SmartDefinitionAtOffset performs Winc/GoLand-style smart navigation:
//   - For concrete funcs/methods/types/vars: jumps directly to definition.
//   - For Go interface types or interface methods: queries implementations,
//     filters out the interface declaration itself, prioritizes production
//     implementations over *_test.go / mocks, and jumps straight to the
//     implementation when unambiguous (or returns Choices when multiple exist).
func (e *Engine) SmartDefinitionAtOffset(ctx context.Context, doc *Document, offset int) (*SmartNavResult, error) {
	pos := offsetToLSPPos(doc.Buffer, offset)
	line, col := pos.Line+1, pos.Character+1
	sym := wordAtOffset(doc.Buffer.String(), offset)

	defs, err := e.Definition(ctx, doc.AbsPath, line, col)
	if err != nil {
		return nil, err
	}
	if len(defs) == 0 {
		return &SmartNavResult{Symbol: sym}, nil
	}

	def := defs[0]
	isSelfDef := filepath.Clean(def.Path) == filepath.Clean(doc.AbsPath) && def.Line == line
	if doc.LanguageID != "go" || !e.isGoInterfaceLocation(def.Path, def.Line) {
		return &SmartNavResult{Symbol: sym, Direct: &def, IsSelfDeclaration: isSelfDef}, nil
	}

	impls, implErr := e.Implementations(ctx, doc.AbsPath, line, col)
	if errors.Is(implErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return nil, context.Canceled
	}
	if implErr != nil || len(impls) == 0 {
		return &SmartNavResult{Symbol: sym, Direct: &def, IsSelfDeclaration: isSelfDef}, nil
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
		return &SmartNavResult{Symbol: sym, Direct: &target, ResolvedToImpl: true}, nil
	}
	// No production impls, single test impl -> jump directly!
	if len(prodImpls) == 0 && len(testImpls) == 1 {
		target := testImpls[0]
		return &SmartNavResult{Symbol: sym, Direct: &target, ResolvedToImpl: true}, nil
	}
	// No concrete implementations found -> fall back to interface definition.
	if len(prodImpls) == 0 && len(testImpls) == 0 {
		return &SmartNavResult{Symbol: sym, Direct: &def}, nil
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
	return &SmartNavResult{Symbol: sym, Choices: choices, ResolvedToImpl: true}, nil
}

func (e *Engine) isGoInterfaceLocation(absPath string, oneBasedLine int) bool {
	if strings.ToLower(filepath.Ext(absPath)) != ".go" || oneBasedLine < 1 {
		return false
	}
	var src string
	e.mu.RLock()
	doc, ok := e.docs[filepath.Clean(absPath)]
	e.mu.RUnlock()
	if ok {
		src = doc.Buffer.String()
	} else {
		data, err := os.ReadFile(absPath)
		if err != nil {
			return false
		}
		src = string(data)
	}
	return isGoInterfaceSourceLine(src, oneBasedLine)
}

func isGoInterfaceSourceLine(src string, oneBasedLine int) bool {
	if oneBasedLine < 1 || strings.TrimSpace(src) == "" {
		return false
	}
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if file == nil {
		return false
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found || n == nil {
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
			if oneBasedLine >= nameLine && oneBasedLine <= ifaceLine {
				found = true
				return false
			}
		} else if iface.Interface.IsValid() && fset.Position(iface.Interface).Line == oneBasedLine {
			found = true
			return false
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
				if oneBasedLine >= startLine && oneBasedLine <= endLine {
					found = true
					return false
				}
			}
		}
		return false
	})
	return found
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

	e.mu.RLock()
	docs := make(map[string]*Document, len(e.docs))
	for k, v := range e.docs {
		docs[k] = v
	}
	diags := make(map[string][]lsp.Diagnostic, len(e.diags))
	for k, v := range e.diags {
		diags[k] = v
	}
	e.mu.RUnlock()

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
	e.mu.RLock()
	openFiles := make([]string, 0, len(e.docs))
	for _, d := range e.docs {
		openFiles = append(openFiles, d.RelPath)
	}
	sort.Strings(openFiles)
	activeRel := ""
	if e.activeFile != "" {
		if d, ok := e.docs[e.activeFile]; ok && d != nil && d.RelPath != "" {
			activeRel = d.RelPath
		} else if archive, inner, ok := deps.ParseZipURI(e.activeFile); ok && inner != "" {
			activeRel = zipDisplayRelPath(archive, inner)
		} else {
			activeRel = e.VirtualRelPath(e.activeFile)
		}
	}
	line, col := e.cursorLine, e.cursorCol
	e.mu.RUnlock()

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
	if line < 1 {
		line = 1
	}
	if col < 1 {
		col = 1
	}
	e.SetActiveCursor(doc.AbsPath, line, col)
	e.notifyNavigate(doc.AbsPath, line, col)
	e.notifyChange()
	return &ReadResult{
		Path:             doc.AbsPath,
		RelPath:          doc.RelPath,
		Content:          doc.Buffer.String(),
		LineCount:        doc.Buffer.LineCount(),
		Modified:         doc.Buffer.Modified(),
		Version:          doc.Buffer.Version(),
		LargeFile:        doc.LargeFile,
		BinaryFile:       doc.BinaryFile,
		SizeBytes:        doc.SizeBytes,
		ExternalReadOnly: doc.ExternalReadOnly,
		VirtualURI:       doc.VirtualURI,
	}, nil
}

func (e *Engine) ReadFile(_ context.Context, path string, startLine, endLine int) (*ReadResult, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	total := doc.Buffer.LineCount()
	content := doc.Buffer.String()
	if startLine > 0 || endLine > 0 {
		if startLine < 1 {
			startLine = 1
		}
		if endLine < 1 || endLine > total {
			endLine = total
		}
		if startLine > endLine {
			content = ""
		} else {
			lines := make([]string, 0, endLine-startLine+1)
			for i := startLine - 1; i < endLine && i < total; i++ {
				lines = append(lines, doc.Buffer.Line(i))
			}
			content = strings.Join(lines, "\n")
		}
	}
	return &ReadResult{
		Path:             doc.AbsPath,
		RelPath:          doc.RelPath,
		Content:          content,
		LineCount:        total,
		Modified:         doc.Buffer.Modified(),
		Version:          doc.Buffer.Version(),
		LargeFile:        doc.LargeFile,
		BinaryFile:       doc.BinaryFile,
		SizeBytes:        doc.SizeBytes,
		ExternalReadOnly: doc.ExternalReadOnly,
		VirtualURI:       doc.VirtualURI,
	}, nil
}

func (e *Engine) EditFile(_ context.Context, req EditRequest) (*EditResult, error) {
	if e.IsExternalPath(req.Path) {
		return nil, ErrReadOnlyExternal
	}
	if _, _, err := e.ensureWithinRoot(req.Path); err != nil {
		return nil, err
	}
	doc, err := e.GetOrOpenDocument(req.Path)
	if err != nil {
		return nil, err
	}
	if doc.ExternalReadOnly {
		return nil, ErrReadOnlyExternal
	}
	if doc.BinaryFile {
		return nil, fmt.Errorf("cannot edit binary file %s", doc.RelPath)
	}

	if req.FullFile {
		e.CapturePreEditSnapshot(doc.AbsPath)
		doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: req.NewText})
	} else {
		if req.OldText == "" {
			return nil, errors.New("old_text is required unless full_file is true")
		}
		cur := doc.Buffer.String()
		idx := strings.Index(cur, req.OldText)
		if idx < 0 {
			return nil, fmt.Errorf("old_text not found in %s", doc.RelPath)
		}
		e.CapturePreEditSnapshot(doc.AbsPath)
		doc.Buffer.EditRemote(editor.Edit{
			Start: idx,
			End:   idx + len(req.OldText),
			Text:  req.NewText,
		})
	}

	e.syncDocToLSP(doc)
	e.MarkAgentEdited(doc.AbsPath)
	saved := false
	if req.Save {
		if err := e.saveDocument(doc); err != nil {
			return nil, err
		}
		saved = true
	}
	e.notifyChange()
	return &EditResult{
		Path:     doc.AbsPath,
		RelPath:  doc.RelPath,
		Modified: doc.Buffer.Modified(),
		Saved:    saved,
		Version:  doc.Buffer.Version(),
	}, nil
}

func (e *Engine) SaveFile(_ context.Context, path string) error {
	if e.IsExternalPath(path) {
		return ErrReadOnlyExternal
	}
	if _, _, err := e.ensureWithinRoot(path); err != nil {
		return err
	}
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return err
	}
	if doc.ExternalReadOnly {
		return ErrReadOnlyExternal
	}
	if err := e.saveDocument(doc); err != nil {
		return err
	}
	e.notifyChange()
	return nil
}

func (e *Engine) saveDocument(doc *Document) error {
	if doc == nil {
		return errors.New("document is nil")
	}
	if doc.ExternalReadOnly {
		return ErrReadOnlyExternal
	}
	if doc.BinaryFile {
		return fmt.Errorf("cannot save binary file %s as text", doc.RelPath)
	}
	var sb strings.Builder
	if _, err := doc.Buffer.WriteTo(&sb); err != nil {
		return err
	}
	if err := os.WriteFile(doc.AbsPath, []byte(sb.String()), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", doc.RelPath, err)
	}
	doc.Buffer.MarkSaved()
	doc.Original.Reset(doc.Buffer.String())
	doc.mu.Lock()
	doc.SizeBytes = int64(sb.Len())
	doc.LargeFile = IsLargeFile(doc.SizeBytes)
	isLarge := doc.LargeFile
	doc.mu.Unlock()
	if !isLarge {
		if client := e.getLSPForDoc(doc); client != nil {
			_ = client.DidSave(doc.URI, doc.Buffer.String())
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
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	client := e.waitForLSP(ctx, doc)
	if client == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := lsp.Position{Line: max(0, line-1), Character: max(0, col-1)}
	locs, err := fn(client, doc.URI, pos)
	if err != nil {
		return nil, err
	}
	out := make([]LocationInfo, 0, len(locs))
	fileLines := make(map[string][]string)
	for _, l := range locs {
		abs := filepath.Clean(lsp.URIToPath(l.URI))
		out = append(out, LocationInfo{
			Path:    abs,
			RelPath: e.VirtualRelPath(abs),
			Line:    l.Range.Start.Line + 1,
			Col:     l.Range.Start.Character + 1,
			Preview: e.readLinePreviewCached(fileLines, abs, l.Range.Start.Line),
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

// EditorConfigFor resolves the effective .editorconfig settings for absPath
// within its owning workspace root so callers (editor tabs, statusbar, formatters)
// can inspect indent style, tab size, EOL, and whitespace normalization rules.
func (e *Engine) EditorConfigFor(absPath string) EditorConfig {
	if strings.TrimSpace(absPath) == "" {
		return EditorConfig{}
	}
	if !filepath.IsAbs(absPath) {
		if resolved, _, err := e.ResolvePath(absPath); err == nil {
			absPath = resolved
		}
	}
	return ParseEditorConfig(e.RootDirForPath(absPath), absPath)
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
	if doc == nil {
		return nil, errors.New("document is nil")
	}
	if doc.ExternalReadOnly {
		return nil, ErrReadOnlyExternal
	}
	if doc.BinaryFile {
		return nil, fmt.Errorf("cannot format binary file %s", doc.RelPath)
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
		if client == nil || doc.LargeFile {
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
		if !formatted {
			src := doc.Buffer.String()
			out, tool, fErr := FormatWithExternalTool(ctx, docRoot, doc.AbsPath, src)
			if fErr == nil {
				if out != src {
					doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: out})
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
		if !formatted {
			if group == "go" {
				src := doc.Buffer.String()
				out, tool, fErr := FormatWithSelectedTool(ctx, docRoot, doc.AbsPath, src, "gofmt")
				if fErr != nil {
					return nil, fErr
				}
				if out != src {
					doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: out})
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
			if client := e.getLSPForDoc(doc); client != nil && !doc.LargeFile {
				e.syncDocToLSP(doc)
				_, _ = e.OrganizeImports(ctx, doc)
			}
		}
		src := doc.Buffer.String()
		out, tool, fErr := FormatWithSelectedTool(ctx, docRoot, doc.AbsPath, src, selected)
		if fErr != nil {
			return nil, fErr
		}
		if out != src {
			doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: out})
		}
		formatted = true
		usedTool = tool
	}

	if ec.HasNormalization() {
		textNormCfg := ec
		textNormCfg.EndOfLine = ""
		if textNormCfg.HasNormalization() {
			cur := doc.Buffer.String()
			if norm := textNormCfg.ApplyNormalization(cur); norm != cur {
				doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: norm})
			}
		}
		if eol := ec.LineEndingString(); eol != "" && (doc.Buffer.LineEnding() != eol || doc.Buffer.MixedLineEndings()) {
			doc.Buffer.SetLineEnding(eol)
		}
	}

	if doc.Buffer.Version() != startVer {
		e.syncDocToLSP(doc)
		e.notifyChange()
	}

	return &EditResult{
		Path:      doc.AbsPath,
		RelPath:   doc.RelPath,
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
	return e.FormatDocument(ctx, doc)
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
	if strings.TrimSpace(dir) == "" || sameDirPath(dir, e.rootDir) {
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
	if wd := strings.TrimSpace(cfg.WorkDir); wd != "" {
		if r, err := e.ResolveWorkspaceRoot(wd); err == nil {
			launchRoot = r.Dir
			if sameDirPath(r.Dir, wd) || strings.EqualFold(r.Name, strings.TrimSuffix(filepath.ToSlash(wd), "/")) {
				cfg.WorkDir = r.Dir
				if !isAttachOrRemote {
					cfg.Program = stripRootPrefixFromPkg(r, strings.TrimSpace(cfg.Program))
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

// RunTests executes `go test -json` in the resolved workspace root (supporting
// req.Root or "<rootName>/<pkg>" prefixes in multi-root mode) and caches the report.
func (e *Engine) RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error) {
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
	targetDir := strings.TrimSpace(rootDir)
	if targetDir == "" {
		targetDir = e.rootDir
	}
	if !req.ModReadonly && e.usesModReadonlyInDir(targetDir) {
		req.ModReadonly = true
	}
	rep, err := gotools.RunTests(ctx, targetDir, req)
	if err != nil {
		return nil, err
	}
	e.toolsMu.Lock()
	e.lastTests = rep
	e.toolsMu.Unlock()
	e.notifyChange()
	return rep, nil
}

// LastTestReport returns the most recent test run report.
func (e *Engine) LastTestReport() *gotools.TestReport {
	e.toolsMu.RLock()
	defer e.toolsMu.RUnlock()
	return e.lastTests
}

// SetLastTestReport stores rep as the cached test report and notifies observers.
func (e *Engine) SetLastTestReport(rep *gotools.TestReport) {
	e.toolsMu.Lock()
	e.lastTests = rep
	e.toolsMu.Unlock()
	e.notifyChange()
}

// RunProfile captures a CPU/Mem pprof report in the resolved workspace root and caches it for the GUI.
func (e *Engine) RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error) {
	target, localPkg, err := e.ResolveRootAndPackage(req.Root, req.Package)
	if err != nil {
		return nil, err
	}
	req.Root = ""
	req.Package = localPkg
	if !req.ModReadonly && e.usesModReadonlyInDir(target.Dir) {
		req.ModReadonly = true
	}
	rep, err := gotools.RunProfile(ctx, target.Dir, req)
	if err != nil {
		return nil, err
	}
	e.toolsMu.Lock()
	e.lastProfile = rep
	e.appendProfileHistoryLocked(rep)
	e.toolsMu.Unlock()
	e.notifyChange()
	return rep, nil
}

// LastProfileReport returns the most recent pprof hotspot report.
func (e *Engine) LastProfileReport() *gotools.ProfileReport {
	e.toolsMu.RLock()
	defer e.toolsMu.RUnlock()
	return e.lastProfile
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

func readLinePreview(absPath string, zeroLine int) string {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	if zeroLine < 0 || zeroLine >= len(lines) {
		return ""
	}
	return strings.TrimSpace(lines[zeroLine])
}

func (e *Engine) readLinePreviewCached(cache map[string][]string, absPath string, zeroLine int) string {
	if zeroLine < 0 {
		return ""
	}
	lines, ok := cache[absPath]
	if !ok {
		text := e.readFileTextForSearch(absPath)
		if text == "" {
			cache[absPath] = nil
			return ""
		}
		lines = strings.Split(text, "\n")
		cache[absPath] = lines
	}
	if zeroLine >= len(lines) {
		return ""
	}
	return strings.TrimSpace(strings.TrimRight(lines[zeroLine], "\r"))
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
	lineCount := buf.LineCount()
	if lineCount == 0 {
		return 0
	}
	line := max(0, min(pos.Line, lineCount-1))
	lineText := buf.Line(line)
	colBytes := utf16UnitsToByteCol(lineText, pos.Character)
	return buf.Offset(editor.Pos{Line: line, Col: colBytes})
}

// offsetToLSPPos converts a UTF-8 byte offset inside buf into an LSP Position.
func offsetToLSPPos(buf *editor.Buffer, offset int) lsp.Position {
	p := buf.Pos(max(0, min(offset, buf.Len())))
	lineText := buf.Line(p.Line)
	u16 := byteColToUTF16Units(lineText, p.Col)
	return lsp.Position{Line: p.Line, Character: u16}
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
