package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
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
)

const maxStderrBytes = 64 << 10 // 64 KiB bounded tail buffer for LSP stderr

// boundedBuffer keeps at most max trailing bytes written by a long-running LSP
// subprocess so noisy servers cannot cause unbounded memory growth.
type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.max <= 0 {
		return n, nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return n, nil
	}
	if overflow := len(b.buf) + len(p) - b.max; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func (b *boundedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.buf)
}

type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("lsp rpc error (%d): %s", e.Code, e.Message)
}

type pendingResponse struct {
	result json.RawMessage
	err    error
}

// workspace/applyEdit carries no ID for the command that caused it.
// Keep at most one such command in flight per server.
type pendingCommand struct {
	id   int64
	ctx  context.Context
	done chan struct{}
}

// Client manages a single LSP language server subprocess over JSON-RPC 2.0 stdio.
type Client struct {
	cfg     ServerConfig
	rootDir string

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr boundedBuffer

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu   sync.Mutex
	pending     map[int64]chan pendingResponse
	command     *pendingCommand
	onApplyEdit func(context.Context, WorkspaceEdit) error

	onDiagnostics func(uri string, diags []Diagnostic)
	onStatus      func(status string)

	progressMu    sync.RWMutex
	progressOrder []string
	progressItems map[string]progressEntry
	progressLast  string
	onProgress    func(summary string)

	logMu sync.RWMutex
	onLog func(level, message string)

	msgReqMu         sync.RWMutex
	onMessageRequest func(title string, msgType int, actions []string) (string, bool)

	showDocMu      sync.RWMutex
	onShowDocument func(uri string, external bool, sel *Range) bool

	closing     atomic.Bool
	closed      atomic.Bool
	done        chan struct{}
	buildFlags  []string
	readyStatus string
}

type progressEntry struct {
	title   string
	message string
}

const defaultGoplsMemLimit = "1GiB"

func applyGoplsMemoryEnv(env []string, memLimit string) []string {
	// Keep Go's default GOGC for gopls so large workspaces don't thrash GC
	// during initial package loading and cross-workspace symbol/method indexing,
	// while bounding steady-state heap growth with a configurable soft GOMEMLIMIT.
	if os.Getenv("GOMEMLIMIT") != "" {
		return env
	}
	limit := strings.TrimSpace(memLimit)
	if strings.EqualFold(limit, "off") || strings.EqualFold(limit, "unlimited") {
		return env
	}
	if limit == "" {
		limit = defaultGoplsMemLimit
	}
	return appendOrReplaceEnv(env, "GOMEMLIMIT", limit)
}

// Start spawns the configured LSP server and completes the initialize handshake.
func Start(ctx context.Context, cfg ServerConfig, rootDir string, onDiag func(uri string, diags []Diagnostic), onStatus func(status string)) (*Client, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root dir: %w", err)
	}

	binPath := ResolveBinary(cfg.Command)
	if binPath == "" {
		return nil, fmt.Errorf("language server %q not found in PATH", cfg.Command)
	}

	args := append([]string(nil), cfg.Args...)
	// Eclipse jdtls requires an isolated -data workspace directory; supply one automatically
	// when launching jdtls directly and the user did not specify -data explicitly.
	baseCmd := strings.TrimSuffix(filepath.Base(cfg.Command), filepath.Ext(cfg.Command))
	if strings.EqualFold(baseCmd, "jdtls") {
		hasDataFlag := false
		for _, a := range args {
			if a == "-data" || strings.HasPrefix(a, "-data=") {
				hasDataFlag = true
				break
			}
		}
		if !hasDataFlag {
			args = append(args, "-data", jdtlsDataDir(absRoot))
		}
	}

	// Launch each workspace window with its own isolated stdio gopls process by default:
	// modern gopls (v0.12+) already shares dependency export data across processes via the
	// on-disk filecache, while per-window processes give accurate per-project RSS, true
	// single-window Restart/GOMEMLIMIT isolation, and zero GC contention across large repos.
	// Users may still explicitly opt into `-remote=auto` via GODE_ENABLE_GOPLS_REMOTE=1 or
	// custom server args.
	if strings.EqualFold(baseCmd, "gopls") && flag.Lookup("test.v") == nil && os.Getenv("GODE_ENABLE_GOPLS_REMOTE") != "" {
		hasRemoteOrListen := false
		for _, a := range args {
			if strings.HasPrefix(a, "-remote") || strings.HasPrefix(a, "-listen") {
				hasRemoteOrListen = true
				break
			}
		}
		if !hasRemoteOrListen {
			if len(args) == 0 {
				args = []string{"-remote=auto", "serve", "-remote.listen.timeout=45s"}
			} else if args[0] == "serve" {
				args = append([]string{"-remote=auto", "serve", "-remote.listen.timeout=45s"}, args[1:]...)
			} else {
				args = append([]string{"-remote=auto"}, args...)
			}
		}
	}

	cmd := exec.Command(binPath, args...)
	cmd.Dir = absRoot
	env := applyServerEnv(os.Environ(), cfg, binPath)
	var initBuildFlags []string
	readyStatus := "ready"
	if cfg.LanguageID == "go" {
		goFlags := strings.TrimSpace(envValue(env, "GOFLAGS"))
		if !cfg.DisableAutoModReadonly && hasInconsistentVendorCtx(ctx, absRoot, env) {
			initBuildFlags = append(initBuildFlags, "-mod=readonly")
			goFlags = appendGoFlag(goFlags, "-mod=readonly")
		}
		for _, fl := range cfg.ExtraBuildFlags {
			fl = strings.TrimSpace(fl)
			if fl == "" {
				continue
			}
			initBuildFlags = append(initBuildFlags, fl)
			goFlags = appendGoFlag(goFlags, fl)
		}
		if len(initBuildFlags) > 0 {
			env = appendOrReplaceEnv(env, "GOFLAGS", goFlags)
			readyStatus = "ready (" + strings.Join(initBuildFlags, " ") + ")"
		}
	}
	cmd.Env = env
	startInOwnProcessGroup(cmd)
	cmd.WaitDelay = 500 * time.Millisecond

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	c := &Client{
		cfg:           cfg,
		rootDir:       absRoot,
		cmd:           cmd,
		stdin:         stdin,
		stdout:        bufio.NewReaderSize(stdout, 64*1024),
		stderr:        boundedBuffer{max: maxStderrBytes},
		pending:       make(map[int64]chan pendingResponse),
		progressItems: make(map[string]progressEntry),
		onDiagnostics: onDiag,
		onStatus:      onStatus,
		done:          make(chan struct{}),
		buildFlags:    initBuildFlags,
		readyStatus:   readyStatus,
	}
	cmd.Stderr = &c.stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cfg.Command, err)
	}

	go c.readLoop()

	if err := c.initialize(ctx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("initialize %s: %w", cfg.Name, err)
	}
	if c.onStatus != nil {
		c.onStatus(readyStatus)
	}
	return c, nil
}

// ReadyStatus returns the status string reported when this client became ready.
func (c *Client) ReadyStatus() string {
	if c.readyStatus == "" {
		return "ready"
	}
	return c.readyStatus
}

// SetApplyEditHandler registers the callback invoked when the language server
// sends a server-initiated workspace/applyEdit request (e.g. gopls extract/fillstruct/add-import).
func (c *Client) SetApplyEditHandler(fn func(edit WorkspaceEdit) error) {
	if fn == nil {
		c.SetApplyEditContextHandler(nil)
		return
	}
	c.SetApplyEditContextHandler(func(_ context.Context, edit WorkspaceEdit) error { return fn(edit) })
}

// SetApplyEditContextHandler preserves the caller's checkpoint for edits
// requested during ExecuteCommand. Unsolicited edits use a background context.
func (c *Client) SetApplyEditContextHandler(fn func(context.Context, WorkspaceEdit) error) {
	c.pendingMu.Lock()
	c.onApplyEdit = fn
	c.pendingMu.Unlock()
}

// SetProgressHandler registers a callback invoked whenever the server's active
// $/progress work-done summary changes (non-empty while indexing/loading, empty when idle).
func (c *Client) SetProgressHandler(fn func(summary string)) {
	c.progressMu.Lock()
	c.onProgress = fn
	c.progressMu.Unlock()
}

// SetLogHandler registers a callback invoked when the language server sends
// window/showMessage or window/logMessage error/warning notifications.
func (c *Client) SetLogHandler(fn func(level, message string)) {
	c.logMu.Lock()
	c.onLog = fn
	c.logMu.Unlock()
}

// SetMessageRequestHandler registers a callback invoked when the language server
// sends a server-initiated window/showMessageRequest request.
func (c *Client) SetMessageRequestHandler(fn func(title string, msgType int, actions []string) (string, bool)) {
	c.msgReqMu.Lock()
	c.onMessageRequest = fn
	c.msgReqMu.Unlock()
}

// SetShowDocumentHandler registers a callback invoked when the language server
// sends a server-initiated window/showDocument request.
func (c *Client) SetShowDocumentHandler(fn func(uri string, external bool, sel *Range) bool) {
	c.showDocMu.Lock()
	c.onShowDocument = fn
	c.showDocMu.Unlock()
}

func (c *Client) emitLog(level, message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	c.logMu.RLock()
	fn := c.onLog
	c.logMu.RUnlock()
	if fn != nil {
		fn(level, message)
	}
}

// ProgressStatus returns the current active LSP work-done progress label
// (e.g. "Loading packages..."), or "" when the server is idle.
func (c *Client) ProgressStatus() string {
	c.progressMu.RLock()
	defer c.progressMu.RUnlock()
	return c.progressSummaryLocked()
}

// HasInconsistentVendor reports whether rootDir has a stale vendor/ directory
// that causes `go` commands to fail with "inconsistent vendoring" unless
// `-mod=readonly` is passed.
func HasInconsistentVendor(rootDir string) bool {
	return hasInconsistentVendorCtx(context.Background(), rootDir, nil)
}

// hasInconsistentVendorCtx checks whether a Go module contains a vendor directory
// that causes `go list` to fail with inconsistent vendoring.
func hasInconsistentVendorCtx(ctx context.Context, rootDir string, baseEnv []string) bool {
	if _, err := os.Stat(filepath.Join(rootDir, "vendor", "modules.txt")); err != nil {
		return false
	}
	cmdEnv := baseEnv
	if len(cmdEnv) == 0 {
		cmdEnv = os.Environ()
	} else {
		cmdEnv = append([]string(nil), cmdEnv...)
	}
	if strings.Contains(envValue(cmdEnv, "GOFLAGS"), "-mod=") {
		return false
	}
	var goBin string
	if goroot := strings.TrimSpace(envValue(cmdEnv, "GOROOT")); goroot != "" {
		goBin = findExecutableInDir(filepath.Join(goroot, "bin"), "go")
	}
	if goBin == "" {
		goBin = ResolveBinary("go")
	}
	if goBin == "" {
		goBin = "go"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, goBin, "list", "-e", ".")
	cmd.Dir = rootDir
	if filepath.IsAbs(goBin) {
		cmdEnv = ensureEnvPathDir(cmdEnv, filepath.Dir(goBin))
	}
	cmd.Env = cmdEnv
	out, err := cmd.CombinedOutput()
	if err == nil {
		return false
	}
	return strings.Contains(string(out), "inconsistent vendoring")
}

func applyServerEnv(baseEnv []string, cfg ServerConfig, binPath string) []string {
	env := append([]string(nil), baseEnv...)
	env = ensureEnvPathDir(env, filepath.Dir(binPath))

	if len(cfg.Env) > 0 {
		keys := make([]string, 0, len(cfg.Env))
		for k := range cfg.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			kTrim := strings.TrimSpace(k)
			vTrim := strings.TrimSpace(cfg.Env[k])
			if kTrim == "" || vTrim == "" {
				continue
			}
			env = appendOrReplaceEnv(env, kTrim, vTrim)
		}
	}

	baseCmd := strings.TrimSuffix(filepath.Base(cfg.Command), filepath.Ext(cfg.Command))
	if strings.EqualFold(baseCmd, "gopls") || cfg.LanguageID == "go" {
		goPathAdded := false
		if goroot := strings.TrimSpace(cfg.Env["GOROOT"]); goroot != "" {
			binDir := filepath.Join(goroot, "bin")
			if goBin := findExecutableInDir(binDir, "go"); goBin != "" {
				env = prependEnvPathDir(env, filepath.Dir(goBin))
				goPathAdded = true
			} else if info, err := os.Stat(binDir); err == nil && info.IsDir() {
				env = prependEnvPathDir(env, binDir)
				goPathAdded = true
			}
		}
		if !goPathAdded {
			if goBin := ResolveBinary("go"); goBin != "" {
				env = ensureEnvPathDir(env, filepath.Dir(goBin))
			} else if goroot := strings.TrimSpace(envValue(env, "GOROOT")); goroot != "" {
				if goBin := findExecutableInDir(filepath.Join(goroot, "bin"), "go"); goBin != "" {
					env = ensureEnvPathDir(env, filepath.Dir(goBin))
				}
			}
		}
		if strings.EqualFold(baseCmd, "gopls") {
			env = applyGoplsMemoryEnv(env, cfg.MemoryLimit)
		}
	} else if strings.EqualFold(baseCmd, "jdtls") {
		if jh := strings.TrimSpace(cfg.Env["JAVA_HOME"]); jh != "" {
			binDir := filepath.Join(jh, "bin")
			if info, err := os.Stat(binDir); err == nil && info.IsDir() {
				env = prependEnvPathDir(env, binDir)
			}
		} else if javaBin, _ := ResolveJavaRuntime(17); javaBin != "" {
			env = ensureEnvPathDir(env, filepath.Dir(javaBin))
			if jh := javaHomeFromBinary(javaBin); jh != "" {
				env = appendOrReplaceEnv(env, "JAVA_HOME", jh)
			}
		}
	} else if strings.EqualFold(baseCmd, "vtsls") ||
		strings.EqualFold(baseCmd, "typescript-language-server") ||
		strings.EqualFold(baseCmd, "basedpyright-langserver") ||
		strings.EqualFold(baseCmd, "pyright-langserver") {
		if nodeBin := ResolveBinary("node"); nodeBin != "" {
			env = ensureEnvPathDir(env, filepath.Dir(nodeBin))
		}
	}
	return env
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):]
		}
	}
	return ""
}

func prependEnvPathDir(env []string, dir string) []string {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "." {
		return env
	}
	cleanDir := filepath.Clean(dir)
	cur := ""
	idx := -1
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			cur = kv[len("PATH="):]
			idx = i
			break
		}
	}
	parts := []string{dir}
	for _, existing := range filepath.SplitList(cur) {
		existing = strings.TrimSpace(existing)
		if existing == "" || filepath.Clean(existing) == cleanDir {
			continue
		}
		parts = append(parts, existing)
	}
	next := strings.Join(parts, string(filepath.ListSeparator))
	if idx >= 0 {
		env[idx] = "PATH=" + next
		return env
	}
	return append(env, "PATH="+next)
}

func ensureEnvPathDir(env []string, dir string) []string {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "." {
		return env
	}
	cur := ""
	idx := -1
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			cur = kv[len("PATH="):]
			idx = i
			break
		}
	}
	for _, existing := range filepath.SplitList(cur) {
		if filepath.Clean(existing) == filepath.Clean(dir) {
			return env
		}
	}
	next := dir
	if cur != "" {
		next = dir + string(filepath.ListSeparator) + cur
	}
	if idx >= 0 {
		env[idx] = "PATH=" + next
		return env
	}
	return append(env, "PATH="+next)
}

func appendModReadonly(existing string) string {
	return appendGoFlag(existing, "-mod=readonly")
}

func appendGoFlag(existing, flagStr string) string {
	existing = strings.TrimSpace(existing)
	flagStr = strings.TrimSpace(flagStr)
	if flagStr == "" {
		return existing
	}
	if existing == "" {
		return flagStr
	}
	return existing + " " + flagStr
}

func appendOrReplaceEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func executableNames(name string) []string {
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		return []string{name + ".exe", name + ".cmd", name + ".bat", name}
	}
	return []string{name}
}

func findExecutableInDir(dir, name string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	for _, n := range executableNames(name) {
		p := filepath.Join(dir, n)
		if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func compareNaturalPath(a, b string) int {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da := a[ia] >= '0' && a[ia] <= '9'
		db := b[ib] >= '0' && b[ib] <= '9'
		if da && db {
			ja := ia
			for ja < len(a) && a[ja] >= '0' && a[ja] <= '9' {
				ja++
			}
			jb := ib
			for jb < len(b) && b[jb] >= '0' && b[jb] <= '9' {
				jb++
			}
			na := strings.TrimLeft(a[ia:ja], "0")
			nb := strings.TrimLeft(b[ib:jb], "0")
			if len(na) != len(nb) {
				if len(na) < len(nb) {
					return -1
				}
				return 1
			}
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			ia, ib = ja, jb
			continue
		}
		if a[ia] != b[ib] {
			if a[ia] < b[ib] {
				return -1
			}
			return 1
		}
		ia++
		ib++
	}
	if ia < len(a) {
		return 1
	}
	if ib < len(b) {
		return -1
	}
	return strings.Compare(a, b)
}

type fallbackGlobSpec struct {
	parent   string
	wildcard string
	suffix   string
}

type fallbackGlobCacheEntry struct {
	modUnixNano int64
	matches     []string
}

var (
	fallbackGlobMu    sync.Mutex
	fallbackGlobCache = map[string]fallbackGlobCacheEntry{}
)

// expandFallbackGlob caches wildcard directory listings keyed by the parent
// directory's mtime so repeated ResolveBinary calls do not re-read large
// directories (such as /opt/homebrew/opt) while still seeing newly created
// version directories or subdirectories immediately.
func expandFallbackGlob(spec fallbackGlobSpec) []string {
	info, err := os.Stat(spec.parent)
	if err != nil || !info.IsDir() {
		return nil
	}
	modNano := info.ModTime().UnixNano()
	key := spec.parent + "\x00" + spec.wildcard

	fallbackGlobMu.Lock()
	ent, ok := fallbackGlobCache[key]
	fallbackGlobMu.Unlock()

	var matchedRoots []string
	if ok && ent.modUnixNano == modNano {
		matchedRoots = ent.matches
	} else {
		raw, gerr := filepath.Glob(filepath.Join(spec.parent, spec.wildcard))
		if gerr == nil && len(raw) > 0 {
			sort.Slice(raw, func(i, j int) bool {
				return compareNaturalPath(raw[i], raw[j]) > 0
			})
			matchedRoots = raw
		}
		fallbackGlobMu.Lock()
		if len(fallbackGlobCache) > 64 {
			clear(fallbackGlobCache)
		}
		fallbackGlobCache[key] = fallbackGlobCacheEntry{
			modUnixNano: modNano,
			matches:     matchedRoots,
		}
		fallbackGlobMu.Unlock()
	}
	if len(matchedRoots) == 0 {
		return nil
	}
	out := make([]string, len(matchedRoots))
	for i, root := range matchedRoots {
		out[i] = filepath.Join(root, spec.suffix)
	}
	return out
}

func findToolFallback(name string) string {
	var dirs []string
	if goroot := strings.TrimSpace(os.Getenv("GOROOT")); goroot != "" {
		dirs = append(dirs, filepath.Join(goroot, "bin"))
	}
	if gopath := strings.TrimSpace(os.Getenv("GOPATH")); gopath != "" {
		for _, gp := range filepath.SplitList(gopath) {
			if gp = strings.TrimSpace(gp); gp != "" {
				dirs = append(dirs, filepath.Join(gp, "bin"))
			}
		}
	}

	home, _ := os.UserHomeDir()
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".g", "go", "bin"),
			filepath.Join(home, ".g", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, "go_path", "bin"),
			filepath.Join(home, "gopath", "bin"),
			filepath.Join(home, "sdk", "go", "bin"),
			filepath.Join(home, ".goenv", "shims"),
			filepath.Join(home, ".goenv", "bin"),
			filepath.Join(home, ".asdf", "shims"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".mise", "shims"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, ".local", "share", "nvim", "mason", "bin"),
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, "Library", "pnpm"),
			filepath.Join(home, ".local", "share", "pnpm"),
			filepath.Join(home, ".pyenv", "shims"),
			filepath.Join(home, ".sdkman", "candidates", "java", "current", "bin"),
		)
	}
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/opt/homebrew/opt/go/bin",
		"/opt/homebrew/opt/go/libexec/bin",
		"/usr/local/bin",
		"/usr/local/go/bin",
		"/usr/local/opt/go/bin",
		"/usr/local/opt/go/libexec/bin",
	)

	// Probe version-managed Go (GoLand/golang.org/dl ~/sdk/go*, mise, gvm, asdf,
	// goenv, Homebrew keg-only go@*) and Node.js (nvm / fnm) installations newest first.
	var globSpecs []fallbackGlobSpec
	if home != "" {
		globSpecs = append(globSpecs,
			fallbackGlobSpec{filepath.Join(home, "sdk"), "go*", "bin"},
			fallbackGlobSpec{filepath.Join(home, ".local", "share", "mise", "installs", "go"), "*", "bin"},
			fallbackGlobSpec{filepath.Join(home, ".gvm", "gos"), "go*", "bin"},
			fallbackGlobSpec{filepath.Join(home, ".asdf", "installs", "golang"), "*", filepath.Join("go", "bin")},
			fallbackGlobSpec{filepath.Join(home, ".goenv", "versions"), "*", "bin"},
		)
	}
	globSpecs = append(globSpecs,
		fallbackGlobSpec{"/opt/homebrew/opt", "go@*", "bin"},
		fallbackGlobSpec{"/opt/homebrew/opt", "go@*", filepath.Join("libexec", "bin")},
		fallbackGlobSpec{"/usr/local/opt", "go@*", "bin"},
		fallbackGlobSpec{"/usr/local/opt", "go@*", filepath.Join("libexec", "bin")},
	)
	if home != "" {
		globSpecs = append(globSpecs,
			fallbackGlobSpec{filepath.Join(home, ".nvm", "versions", "node"), "*", "bin"},
			fallbackGlobSpec{filepath.Join(home, ".local", "share", "fnm", "node-versions"), "*", filepath.Join("installation", "bin")},
			fallbackGlobSpec{filepath.Join(home, "Library", "Application Support", "fnm", "node-versions"), "*", filepath.Join("installation", "bin")},
		)
	}
	for _, spec := range globSpecs {
		dirs = append(dirs, expandFallbackGlob(spec)...)
	}
	for _, dir := range dirs {
		if p := findExecutableInDir(dir, name); p != "" {
			return p
		}
	}
	return ""
}

func (c *Client) initialize(ctx context.Context) error {
	rootURI := PathToURI(c.rootDir)
	params := map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		"rootPath":  c.rootDir,
		"clientInfo": map[string]any{
			"name":    "gode",
			"version": "0.1.0",
		},
		"workspaceFolders": []map[string]any{
			{
				"uri":  rootURI,
				"name": filepath.Base(c.rootDir),
			},
		},
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"synchronization": map[string]any{
					"dynamicRegistration": false,
					"didSave":             true,
				},
				"completion": map[string]any{
					"completionItem": map[string]any{
						"snippetSupport":       true,
						"documentationFormat":  []string{"markdown", "plaintext"},
						"insertReplaceSupport": false,
						"deprecatedSupport":    true,
						"resolveSupport": map[string]any{
							"properties": []string{"documentation", "detail", "additionalTextEdits"},
						},
					},
				},
				"signatureHelp": map[string]any{
					"signatureInformation": map[string]any{
						"documentationFormat":  []string{"markdown", "plaintext"},
						"parameterInformation": map[string]any{"labelOffsetSupport": true},
					},
				},
				"inlayHint": map[string]any{
					"dynamicRegistration": false,
				},
				"callHierarchy": map[string]any{
					"dynamicRegistration": false,
				},
				"typeHierarchy": map[string]any{
					"dynamicRegistration": false,
				},
				"selectionRange": map[string]any{
					"dynamicRegistration": false,
				},
				"documentHighlight": map[string]any{
					"dynamicRegistration": false,
				},
				"codeLens": map[string]any{
					"dynamicRegistration": false,
				},
				"typeDefinition": map[string]any{
					"linkSupport": false,
				},
				"hover": map[string]any{
					"contentFormat": []string{"markdown", "plaintext"},
				},
				"definition": map[string]any{
					"linkSupport": false,
				},
				"implementation": map[string]any{
					"linkSupport": false,
				},
				"references": map[string]any{},
				"documentSymbol": map[string]any{
					"hierarchicalDocumentSymbolSupport": true,
				},
				"publishDiagnostics": map[string]any{
					"relatedInformation": true,
				},
				"rename": map[string]any{
					"prepareSupport": true,
				},
				"codeAction": map[string]any{
					"codeActionLiteralSupport": map[string]any{
						"codeActionKind": map[string]any{
							"valueSet": []string{
								"quickfix",
								"refactor",
								"refactor.extract",
								"refactor.inline",
								"refactor.rewrite",
								"source",
								"source.organizeImports",
							},
						},
					},
				},
			},
			"window": map[string]any{
				"workDoneProgress": true,
				"showMessage": map[string]any{
					"messageActionItem": map[string]any{
						"additionalPropertiesSupport": false,
					},
				},
				"showDocument": map[string]any{
					"support": true,
				},
			},
			"workspace": map[string]any{
				"applyEdit":        true,
				"workspaceFolders": true,
				"configuration":    true,
				"symbol":           map[string]any{},
				"workspaceEdit": map[string]any{
					"documentChanges": true,
				},
			},
		},
	}

	if len(c.cfg.InitOptions) > 0 {
		params["initializationOptions"] = c.cfg.InitOptions
	} else if c.cfg.CanonicalKey() == "go" {
		params["initializationOptions"] = c.defaultGoplsSettings()
	} else if c.cfg.CanonicalKey() == "typescript" {
		params["initializationOptions"] = map[string]any{
			"hostInfo": "gode",
			"preferences": map[string]any{
				"includeInlayParameterNameHints":           "literals",
				"includeInlayFunctionLikeReturnTypeHints":  true,
				"includeInlayVariableTypeHints":            false,
				"includeInlayPropertyDeclarationTypeHints": true,
				"includeInlayFunctionParameterTypeHints":   true,
				"includeInlayEnumMemberValueHints":         true,
				"importModuleSpecifierPreference":          "shortest",
				"includeCompletionsForModuleExports":       true,
				"includeCompletionsWithInsertText":         true,
			},
		}
	}

	var initResult json.RawMessage
	if err := c.Call(ctx, "initialize", params, &initResult); err != nil {
		return err
	}
	return c.Notify("initialized", map[string]any{})
}

// Stderr returns the trailing captured stderr output (capped at 64 KiB).
func (c *Client) Stderr() string {
	return c.stderr.String()
}

// PID returns the OS process ID of the running language server process, or 0 if closed.
func (c *Client) PID() int {
	if c == nil || c.closed.Load() || c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// Close shuts down the language server gracefully by attempting a best-effort
// LSP shutdown request (500ms timeout) before sending the exit notification.
// Gives the process up to 1.2s to clean up temp dirs (e.g. gopls-tempmod*)
// before killing the entire process group, and strictly bounds cmd.Wait so a
// lingering child holding stderr can never hang shutdown or restart.
func (c *Client) Close() error {
	if !c.closing.CompareAndSwap(false, true) {
		return nil
	}
	graceDone := make(chan struct{})
	go func() {
		defer close(graceDone)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_ = c.Call(ctx, "shutdown", nil, nil)
		cancel()
		_ = c.Notify("exit", nil)
	}()
	select {
	case <-graceDone:
	case <-time.After(600 * time.Millisecond):
	}

	c.closed.Store(true)
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		waitCh := make(chan error, 1)
		go func() {
			waitCh <- c.cmd.Wait()
		}()
		select {
		case <-waitCh:
			killProcessGroup(c.cmd)
		case <-time.After(1200 * time.Millisecond):
			killProcessGroup(c.cmd)
			select {
			case <-waitCh:
			case <-time.After(800 * time.Millisecond):
			}
		}
	}
	return nil
}

// Call sends a JSON-RPC request and waits for the server's response.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	if c.closed.Load() {
		return errors.New("lsp client closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	id := c.nextID.Add(1)
	rawID := json.RawMessage(strconv.FormatInt(id, 10))
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}

	ch := make(chan pendingResponse, 1)
	c.pendingMu.Lock()
	if method == "workspace/executeCommand" {
		for c.command != nil {
			done := c.command.done
			c.pendingMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.done:
				return errors.New("lsp server exited")
			case <-done:
			}
			c.pendingMu.Lock()
		}
		if err := ctx.Err(); err != nil {
			c.pendingMu.Unlock()
			return err
		}
		c.command = &pendingCommand{id: id, ctx: ctx, done: make(chan struct{})}
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	msg := rpcMessage{
		JSONRPC: "2.0",
		ID:      &rawID,
		Method:  method,
		Params:  rawParams,
	}
	if err := c.writeMessage(msg); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.finishCommandLocked(id)
		c.pendingMu.Unlock()
		return err
	}

	select {
	case resp := <-ch:
		if resp.err != nil {
			return resp.err
		}
		if out != nil && len(resp.result) > 0 && string(resp.result) != "null" {
			if err := json.Unmarshal(resp.result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		// The server may still send edits before replying to cancellation.
		// Retain the cancelled command so those edits are rejected.
		c.pendingMu.Unlock()
		if !c.closing.Load() && !c.closed.Load() {
			go func(cancelID int64) {
				_ = c.Notify("$/cancelRequest", map[string]any{"id": cancelID})
			}(id)
		}
		return ctx.Err()
	case <-c.done:
		return errors.New("lsp server exited")
	}
}

func (c *Client) finishCommandLocked(id int64) {
	if c.command != nil && c.command.id == id {
		close(c.command.done)
		c.command = nil
	}
}

// Notify sends a JSON-RPC notification without expecting a reply.
func (c *Client) Notify(method string, params any) error {
	if c.closed.Load() {
		return errors.New("lsp client closed")
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	return c.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  rawParams,
	})
}

func (c *Client) writeMessage(msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() || c.stdin == nil {
		return errors.New("lsp client closed")
	}
	if _, err := io.WriteString(c.stdin, header); err != nil {
		return err
	}
	_, err = c.stdin.Write(body)
	return err
}

func (c *Client) readLoop() {
	defer func() {
		close(c.done)
		c.clearProgress()
		c.failAllPending(errors.New("lsp server closed"))
		if c.onStatus != nil {
			c.onStatus("disconnected")
		}
	}()

	for {
		contentLen := -1
		for {
			line, err := c.stdout.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				v := strings.TrimSpace(line[len("content-length:"):])
				n, err := strconv.Atoi(v)
				if err == nil {
					contentLen = n
				}
			}
		}
		if contentLen <= 0 {
			continue
		}

		body := make([]byte, contentLen)
		if _, err := io.ReadFull(c.stdout, body); err != nil {
			return
		}

		var msg rpcMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		// Server response to our request.
		if msg.Method == "" && msg.ID != nil {
			var id int64
			if err := json.Unmarshal(*msg.ID, &id); err == nil {
				c.pendingMu.Lock()
				c.finishCommandLocked(id)
				ch, ok := c.pending[id]
				if ok {
					delete(c.pending, id)
				}
				c.pendingMu.Unlock()
				if ok {
					var err error
					if msg.Error != nil {
						err = msg.Error
					}
					ch <- pendingResponse{result: msg.Result, err: err}
				}
			}
			continue
		}

		// Server-initiated request (must reply so gopls doesn't block).
		if msg.Method != "" && msg.ID != nil {
			c.handleServerRequest(msg)
			continue
		}

		// Server notification.
		if msg.Method != "" {
			c.handleNotification(msg)
		}
	}
}

func (c *Client) handleServerRequest(msg rpcMessage) {
	switch msg.Method {
	case "window/showMessageRequest", "window/showDocument":
		go c.handleAsyncServerRequest(msg)
		return
	}

	var result any
	switch msg.Method {
	case "workspace/configuration":
		var params struct {
			Items []struct {
				Section string `json:"section"`
			} `json:"items"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		res := make([]any, len(params.Items))
		for i, item := range params.Items {
			if len(c.cfg.Settings) > 0 {
				if item.Section != "" {
					if sub, ok := c.cfg.Settings[item.Section]; ok {
						res[i] = sub
						continue
					}
				}
				res[i] = c.cfg.Settings
				continue
			}
			if c.cfg.CanonicalKey() == "go" {
				res[i] = c.defaultGoplsSettings()
				continue
			}
			res[i] = map[string]any{}
		}
		result = res
	case "workspace/applyEdit":
		var params ApplyWorkspaceEditParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			result = ApplyWorkspaceEditResult{Applied: false, FailureReason: err.Error()}
		} else {
			c.pendingMu.Lock()
			fn := c.onApplyEdit
			ctx := context.Background()
			if c.command != nil {
				ctx = c.command.ctx
			}
			c.pendingMu.Unlock()
			if fn == nil {
				result = ApplyWorkspaceEditResult{Applied: false, FailureReason: "no applyEdit handler registered"}
			} else if err := ctx.Err(); err != nil {
				result = ApplyWorkspaceEditResult{Applied: false, FailureReason: err.Error()}
			} else if err := fn(ctx, params.Edit); err != nil {
				result = ApplyWorkspaceEditResult{Applied: false, FailureReason: err.Error()}
			} else {
				result = ApplyWorkspaceEditResult{Applied: true}
			}
		}
	default:
		result = nil
	}
	rawResult, _ := json.Marshal(result)
	_ = c.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result:  rawResult,
	})
}

func (c *Client) handleAsyncServerRequest(msg rpcMessage) {
	var rawResult json.RawMessage
	switch msg.Method {
	case "window/showMessageRequest":
		var params ShowMessageRequestParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			rawResult = json.RawMessage("null")
		} else {
			c.msgReqMu.RLock()
			fn := c.onMessageRequest
			c.msgReqMu.RUnlock()
			if fn == nil {
				rawResult = json.RawMessage("null")
			} else {
				actions := make([]string, 0, len(params.Actions))
				for _, a := range params.Actions {
					actions = append(actions, a.Title)
				}
				chosen, ok := fn(params.Message, params.Type, actions)
				if !ok || chosen == "" {
					rawResult = json.RawMessage("null")
				} else {
					rawResult, _ = json.Marshal(MessageActionItem{Title: chosen})
				}
			}
		}
	case "window/showDocument":
		var params ShowDocumentParams
		res := ShowDocumentResult{Success: false}
		if err := json.Unmarshal(msg.Params, &params); err == nil {
			c.showDocMu.RLock()
			fn := c.onShowDocument
			c.showDocMu.RUnlock()
			if fn != nil {
				res.Success = fn(params.URI, params.External, params.Selection)
			}
		}
		rawResult, _ = json.Marshal(res)
	default:
		rawResult = json.RawMessage("null")
	}
	if c.closed.Load() {
		return
	}
	_ = c.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result:  rawResult,
	})
}

var defaultGoplsExcludeFilters = []string{
	"-**/node_modules",
	"-**/.git",
	"-**/vendor",
	"-**/.codegraph",
	"-**/dist",
	"-**/build",
	"-**/target",
	"-**/.next",
	"-**/.venv",
	"-**/venv",
	"-**/.agents",
	"-**/.claude",
	"-**/.cursor",
	"-**/.idea",
	"-**/.vscode",
	"-**/.superpowers",
	"-**/.worktrees",
	"-**/.cache",
	"-**/.gode",
	"-**/docs",
	"-**/changes",
	"-**/coverage",
	"-**/tmp",
	"-**/.tmp",
}

// BuildGoplsDirectoryFilters builds gopls directoryFilters combining optional
// per-workspace scoped include directories ("-", "+dir", ...) with standard and
// user-configured exclusions.
func BuildGoplsDirectoryFilters(scopedDirs, extraExcludes []string) []string {
	var filters []string
	seen := make(map[string]bool, len(defaultGoplsExcludeFilters)+len(scopedDirs)+len(extraExcludes)+2)
	add := func(f string) {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			return
		}
		seen[f] = true
		filters = append(filters, f)
	}

	var cleanScoped []string
	for _, d := range scopedDirs {
		d = strings.Trim(filepath.ToSlash(strings.TrimSpace(d)), "/")
		d = strings.TrimPrefix(d, "./")
		if d == "" || d == "." || strings.Contains(d, "..") {
			continue
		}
		cleanScoped = append(cleanScoped, d)
	}
	if len(cleanScoped) > 0 {
		add("-")
		for _, d := range cleanScoped {
			add("+" + d)
		}
	}

	for _, ex := range defaultGoplsExcludeFilters {
		add(ex)
	}
	for _, raw := range extraExcludes {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.HasPrefix(raw, "-") && !strings.HasPrefix(raw, "+") {
			raw = "-" + strings.TrimPrefix(filepath.ToSlash(raw), "./")
		}
		add(raw)
	}
	return filters
}

// BuildGoplsSettings constructs the gopls initializationOptions map for cfg.
func BuildGoplsSettings(cfg ServerConfig, buildFlags []string) map[string]any {
	opts := map[string]any{
		"directoryFilters": BuildGoplsDirectoryFilters(cfg.ScopedDirs, cfg.ExtraExcludeDirs),
		"symbolScope":      "workspace",
		"diagnosticsDelay": "1s",
		"codelenses": map[string]any{
			"generate":           true,
			"regenerate_cgo":     false,
			"run_govulncheck":    true,
			"test":               false,
			"tidy":               true,
			"upgrade_dependency": true,
			"vendor":             false,
		},
	}
	if cfg.LightweightTagView {
		// On-demand build-tag views (e.g. -tags=wireinject) only need navigation,
		// hover, completion, and save-time diagnostics without continuous edit-time
		// workspace-wide deep analysis or inlay hint overhead.
		opts["diagnosticsDelay"] = "1500ms"
		opts["diagnosticsTrigger"] = "Save"
		opts["staticcheck"] = false
	} else {
		hints := map[string]any{
			"assignVariableTypes":    true,
			"compositeLiteralFields": true,
			"constantValues":         true,
			"functionTypeParameters": true,
			"ignoredError":           true,
			"parameterNames":         true,
			"rangeVariableTypes":     true,
		}
		if cfg.GoplsCompositeLiteralTypes {
			hints["compositeLiteralTypes"] = true
		}
		opts["hints"] = hints
		if cfg.GoplsStaticcheck {
			opts["staticcheck"] = true
		}
	}
	if len(buildFlags) > 0 {
		opts["buildFlags"] = buildFlags
	}
	return opts
}

func (c *Client) defaultGoplsSettings() map[string]any {
	return BuildGoplsSettings(c.cfg, c.buildFlags)
}

func (c *Client) handleNotification(msg rpcMessage) {
	switch msg.Method {
	case "textDocument/publishDiagnostics":
		var p PublishDiagnosticsParams
		if err := json.Unmarshal(msg.Params, &p); err == nil && c.onDiagnostics != nil {
			c.onDiagnostics(p.URI, p.Diagnostics)
		}
	case "$/progress":
		c.handleProgress(msg.Params)
	case "window/showMessage":
		var p struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(msg.Params, &p); err == nil && strings.TrimSpace(p.Message) != "" {
			switch p.Type {
			case 1:
				_, _ = c.stderr.Write([]byte("lsp error: " + p.Message + "\n"))
				c.emitLog("error", p.Message)
				if strings.Contains(p.Message, "Error loading workspace") && c.onStatus != nil {
					c.onStatus("error: workspace load failed")
				}
			case 2:
				_, _ = c.stderr.Write([]byte("lsp warn: " + p.Message + "\n"))
				c.emitLog("warn", p.Message)
			case 3:
				c.emitLog("info", p.Message)
			}
		}
	case "window/logMessage":
		var p struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(msg.Params, &p); err == nil && strings.TrimSpace(p.Message) != "" {
			switch p.Type {
			case 1:
				_, _ = c.stderr.Write([]byte("lsp log error: " + p.Message + "\n"))
				c.emitLog("error", p.Message)
			case 2:
				c.emitLog("warn", p.Message)
			}
		}
	}
}

func (c *Client) handleProgress(raw json.RawMessage) {
	var p struct {
		Token json.RawMessage `json:"token"`
		Value struct {
			Kind    string `json:"kind"`
			Title   string `json:"title"`
			Message string `json:"message"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	token := strings.TrimSpace(string(p.Token))
	if token == "" {
		return
	}

	c.progressMu.Lock()
	if c.progressItems == nil {
		c.progressItems = make(map[string]progressEntry)
	}
	switch p.Value.Kind {
	case "begin":
		if _, exists := c.progressItems[token]; !exists {
			c.progressOrder = append(c.progressOrder, token)
		}
		c.progressItems[token] = progressEntry{
			title:   strings.TrimSpace(p.Value.Title),
			message: strings.TrimSpace(p.Value.Message),
		}
	case "report":
		cur, exists := c.progressItems[token]
		if !exists {
			c.progressOrder = append(c.progressOrder, token)
		}
		if t := strings.TrimSpace(p.Value.Title); t != "" {
			cur.title = t
		}
		if m := strings.TrimSpace(p.Value.Message); m != "" {
			cur.message = m
		}
		c.progressItems[token] = cur
	case "end":
		delete(c.progressItems, token)
		for i, tok := range c.progressOrder {
			if tok == token {
				c.progressOrder = append(c.progressOrder[:i], c.progressOrder[i+1:]...)
				break
			}
		}
	default:
		c.progressMu.Unlock()
		return
	}
	summary := c.progressSummaryLocked()
	changed := summary != c.progressLast
	if changed {
		c.progressLast = summary
	}
	fn := c.onProgress
	c.progressMu.Unlock()

	if changed && fn != nil {
		fn(summary)
	}
}

func (c *Client) clearProgress() {
	c.progressMu.Lock()
	c.progressOrder = nil
	c.progressItems = nil
	changed := c.progressLast != ""
	c.progressLast = ""
	fn := c.onProgress
	c.progressMu.Unlock()
	if changed && fn != nil {
		fn("")
	}
}

func (c *Client) progressSummaryLocked() string {
	for i := len(c.progressOrder) - 1; i >= 0; i-- {
		ent, ok := c.progressItems[c.progressOrder[i]]
		if !ok {
			continue
		}
		if ent.title != "" && ent.message != "" && !strings.EqualFold(ent.title, ent.message) {
			return ent.title + ": " + ent.message
		}
		if ent.title != "" {
			return ent.title
		}
		if ent.message != "" {
			return ent.message
		}
		return "indexing"
	}
	return ""
}

func (c *Client) failAllPending(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for id, ch := range c.pending {
		ch <- pendingResponse{err: err}
		delete(c.pending, id)
	}
}

// --- High-level LSP document & query methods ---

func (c *Client) DidOpen(uri, languageID string, version int, text string) error {
	return c.Notify("textDocument/didOpen", map[string]any{
		"textDocument": TextDocumentItem{
			URI:        uri,
			LanguageID: languageID,
			Version:    version,
			Text:       text,
		},
	})
}

func (c *Client) DidChange(uri string, version int, text string) error {
	return c.Notify("textDocument/didChange", map[string]any{
		"textDocument": VersionedTextDocumentIdentifier{
			URI:     uri,
			Version: version,
		},
		"contentChanges": []map[string]any{
			{"text": text},
		},
	})
}

func (c *Client) DidSave(uri string, text string) error {
	return c.Notify("textDocument/didSave", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"text":         text,
	})
}

func (c *Client) DidClose(uri string) error {
	return c.Notify("textDocument/didClose", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
	})
}

func (c *Client) Hover(ctx context.Context, uri string, pos Position) (*Hover, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/hover", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var h Hover
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

func (c *Client) Completion(ctx context.Context, uri string, pos Position) ([]CompletionItem, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/completion", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var list CompletionList
	if err := json.Unmarshal(raw, &list); err == nil && (list.Items != nil || bytes.Contains(raw, []byte(`"items"`))) {
		return list.Items, nil
	}
	var items []CompletionItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func (c *Client) Definition(ctx context.Context, uri string, pos Position) ([]Location, error) {
	return c.queryLocations(ctx, "textDocument/definition", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	})
}

func (c *Client) Implementation(ctx context.Context, uri string, pos Position) ([]Location, error) {
	return c.queryLocations(ctx, "textDocument/implementation", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	})
}

func (c *Client) References(ctx context.Context, uri string, pos Position, includeDecl bool) ([]Location, error) {
	return c.queryLocations(ctx, "textDocument/references", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"position":     pos,
		"context":      map[string]any{"includeDeclaration": includeDecl},
	})
}

func (c *Client) queryLocations(ctx context.Context, method string, params any) ([]Location, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, method, params, &raw); err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	// Try []Location
	var locs []Location
	if err := json.Unmarshal(raw, &locs); err == nil && len(locs) > 0 && locs[0].URI != "" {
		return locs, nil
	}
	// Try single Location
	var single Location
	if err := json.Unmarshal(raw, &single); err == nil && single.URI != "" {
		return []Location{single}, nil
	}
	// Try []LocationLink
	var links []LocationLink
	if err := json.Unmarshal(raw, &links); err == nil && len(links) > 0 {
		out := make([]Location, 0, len(links))
		for _, l := range links {
			r := l.TargetSelectionRange
			if r.Start == r.End {
				r = l.TargetRange
			}
			out = append(out, Location{URI: l.TargetURI, Range: r})
		}
		return out, nil
	}
	return nil, nil
}

func (c *Client) DocumentSymbols(ctx context.Context, uri string) ([]DocumentSymbol, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/documentSymbol", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var syms []DocumentSymbol
	if err := json.Unmarshal(raw, &syms); err == nil && (len(syms) == 0 || syms[0].SelectionRange.End.Line > 0 || syms[0].SelectionRange.End.Character > 0 || syms[0].Range.End.Line > 0 || syms[0].Range.End.Character > 0) {
		return syms, nil
	}
	var flat []SymbolInformation
	if err := json.Unmarshal(raw, &flat); err == nil {
		out := make([]DocumentSymbol, 0, len(flat))
		for _, s := range flat {
			out = append(out, DocumentSymbol{
				Name:           s.Name,
				Kind:           s.Kind,
				Range:          s.Location.Range,
				SelectionRange: s.Location.Range,
			})
		}
		return out, nil
	}
	return syms, nil
}

func (c *Client) Formatting(ctx context.Context, uri string, tabSize int, insertSpaces bool) ([]TextEdit, error) {
	var edits []TextEdit
	err := c.Call(ctx, "textDocument/formatting", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"options": map[string]any{
			"tabSize":      tabSize,
			"insertSpaces": insertSpaces,
		},
	}, &edits)
	return edits, err
}

// PrepareRename checks whether the symbol at pos can be renamed and returns its range/placeholder.
func (c *Client) PrepareRename(ctx context.Context, uri string, pos Position) (*PrepareRenameResult, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/prepareRename", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var res PrepareRenameResult
	if err := json.Unmarshal(raw, &res); err == nil && (res.Placeholder != "" || res.Range.End != res.Range.Start) {
		return &res, nil
	}
	var rng Range
	if err := json.Unmarshal(raw, &rng); err == nil && rng.End != rng.Start {
		return &PrepareRenameResult{Range: rng}, nil
	}
	return nil, nil
}

// Rename invokes textDocument/rename across the workspace and returns a WorkspaceEdit.
func (c *Client) Rename(ctx context.Context, uri string, pos Position, newName string) (*WorkspaceEdit, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/rename", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"position":     pos,
		"newName":      newName,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var edit WorkspaceEdit
	if err := json.Unmarshal(raw, &edit); err != nil {
		return nil, err
	}
	return &edit, nil
}

// CodeActions queries textDocument/codeAction for quick fixes, refactors, and source.organizeImports.
func (c *Client) CodeActions(ctx context.Context, uri string, rng Range, diags []Diagnostic, only []string) ([]CodeAction, error) {
	if diags == nil {
		diags = []Diagnostic{}
	}
	ctxObj := map[string]any{
		"diagnostics": diags,
	}
	if len(only) > 0 {
		ctxObj["only"] = only
	}
	var raw []json.RawMessage
	err := c.Call(ctx, "textDocument/codeAction", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"range":        rng,
		"context":      ctxObj,
	}, &raw)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	out := make([]CodeAction, 0, len(raw))
	for _, item := range raw {
		var ca CodeAction
		if err := json.Unmarshal(item, &ca); err == nil && ca.Title != "" {
			if ca.Edit != nil || ca.Command != nil {
				out = append(out, ca)
				continue
			}
			// Could be a bare LSP Command object (command field at top-level).
			var bareCmd Command
			if err := json.Unmarshal(item, &bareCmd); err == nil && bareCmd.Command != "" {
				out = append(out, CodeAction{
					Title:   bareCmd.Title,
					Kind:    "quickfix",
					Command: &bareCmd,
				})
			}
		}
	}
	return out, nil
}

// ExecuteCommand invokes workspace/executeCommand on the language server.
func (c *Client) ExecuteCommand(ctx context.Context, cmd Command) error {
	return c.Call(ctx, "workspace/executeCommand", map[string]any{
		"command":   cmd.Command,
		"arguments": cmd.Arguments,
	}, nil)
}

// DidChangeWatchedFiles notifies gopls that workspace files changed on disk.
func (c *Client) DidChangeWatchedFiles(changes []FileEvent) error {
	if len(changes) == 0 {
		return nil
	}
	return c.Notify("workspace/didChangeWatchedFiles", map[string]any{
		"changes": changes,
	})
}

// JavaProjectConfigurationUpdate notifies Eclipse JDT.LS (jdtls) that a build
// manifest (pom.xml, build.gradle, etc.) changed and project classpath/dependencies
// should be refreshed.
func (c *Client) JavaProjectConfigurationUpdate(manifestURI string) error {
	manifestURI = strings.TrimSpace(manifestURI)
	if manifestURI == "" {
		return nil
	}
	return c.Notify("java/projectConfigurationUpdate", TextDocumentIdentifier{URI: manifestURI})
}

// ResolveCompletionItem calls completionItem/resolve to populate documentation
// and additionalTextEdits (such as auto-imports for unimported Go packages).
func (c *Client) ResolveCompletionItem(ctx context.Context, item CompletionItem) (*CompletionItem, error) {
	var resolved CompletionItem
	if err := c.Call(ctx, "completionItem/resolve", item, &resolved); err != nil {
		return nil, err
	}
	if resolved.Label == "" {
		return &item, nil
	}
	return &resolved, nil
}

// SignatureHelp queries textDocument/signatureHelp for active call parameter hints.
func (c *Client) SignatureHelp(ctx context.Context, uri string, pos Position) (*SignatureHelp, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/signatureHelp", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var sh SignatureHelp
	if err := json.Unmarshal(raw, &sh); err != nil {
		return nil, err
	}
	return &sh, nil
}

// InlayHints queries textDocument/inlayHint for parameter names and inferred types.
func (c *Client) InlayHints(ctx context.Context, uri string, rng Range) ([]InlayHint, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/inlayHint", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"range":        rng,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var hints []InlayHint
	if err := json.Unmarshal(raw, &hints); err != nil {
		return nil, err
	}
	return hints, nil
}

// TypeDefinition queries textDocument/typeDefinition for GoLand Cmd+Shift+B navigation.
func (c *Client) TypeDefinition(ctx context.Context, uri string, pos Position) ([]Location, error) {
	return c.queryLocations(ctx, "textDocument/typeDefinition", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	})
}

// WorkspaceSymbols queries workspace/symbol for project-wide symbol jump.
func (c *Client) WorkspaceSymbols(ctx context.Context, query string) ([]SymbolInformation, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "workspace/symbol", map[string]any{
		"query": query,
	}, &raw)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err
	}
	var syms []SymbolInformation
	if err := json.Unmarshal(raw, &syms); err != nil {
		return nil, err
	}
	return syms, nil
}

func isEmptyOrNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// PrepareCallHierarchy queries textDocument/prepareCallHierarchy for the symbol at pos.
func (c *Client) PrepareCallHierarchy(ctx context.Context, uri string, pos Position) ([]CallHierarchyItem, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/prepareCallHierarchy", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var items []CallHierarchyItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// IncomingCalls queries callHierarchy/incomingCalls for the callers of item.
func (c *Client) IncomingCalls(ctx context.Context, item CallHierarchyItem) ([]CallHierarchyIncomingCall, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "callHierarchy/incomingCalls", map[string]any{
		"item": item,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var calls []CallHierarchyIncomingCall
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, err
	}
	return calls, nil
}

// OutgoingCalls queries callHierarchy/outgoingCalls for the callees of item.
func (c *Client) OutgoingCalls(ctx context.Context, item CallHierarchyItem) ([]CallHierarchyOutgoingCall, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "callHierarchy/outgoingCalls", map[string]any{
		"item": item,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var calls []CallHierarchyOutgoingCall
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, err
	}
	return calls, nil
}

// PrepareTypeHierarchy queries textDocument/prepareTypeHierarchy for the type at pos.
func (c *Client) PrepareTypeHierarchy(ctx context.Context, uri string, pos Position) ([]TypeHierarchyItem, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/prepareTypeHierarchy", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var items []TypeHierarchyItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// Supertypes queries typeHierarchy/supertypes for the supertypes of item.
func (c *Client) Supertypes(ctx context.Context, item TypeHierarchyItem) ([]TypeHierarchyItem, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "typeHierarchy/supertypes", map[string]any{
		"item": item,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var items []TypeHierarchyItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// Subtypes queries typeHierarchy/subtypes for the subtypes of item.
func (c *Client) Subtypes(ctx context.Context, item TypeHierarchyItem) ([]TypeHierarchyItem, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "typeHierarchy/subtypes", map[string]any{
		"item": item,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var items []TypeHierarchyItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// SelectionRange queries textDocument/selectionRange for nested syntactic selection ranges.
func (c *Client) SelectionRange(ctx context.Context, uri string, positions []Position) ([]SelectionRange, error) {
	if positions == nil {
		positions = []Position{}
	}
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/selectionRange", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
		"positions":    positions,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var ranges []SelectionRange
	if err := json.Unmarshal(raw, &ranges); err != nil {
		return nil, err
	}
	return ranges, nil
}

// DocumentHighlight queries textDocument/documentHighlight for read/write symbol occurrences.
func (c *Client) DocumentHighlight(ctx context.Context, uri string, pos Position) ([]DocumentHighlight, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/documentHighlight", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     pos,
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var highlights []DocumentHighlight
	if err := json.Unmarshal(raw, &highlights); err != nil {
		return nil, err
	}
	return highlights, nil
}

// CodeLens queries textDocument/codeLens for actionable annotations in a document.
func (c *Client) CodeLens(ctx context.Context, uri string) ([]CodeLens, error) {
	var raw json.RawMessage
	err := c.Call(ctx, "textDocument/codeLens", map[string]any{
		"textDocument": TextDocumentIdentifier{URI: uri},
	}, &raw)
	if err != nil || isEmptyOrNullJSON(raw) {
		return nil, err
	}
	var lenses []CodeLens
	if err := json.Unmarshal(raw, &lenses); err != nil {
		return nil, err
	}
	return lenses, nil
}

// CodeLensResolve calls codeLens/resolve to populate the Command of an unresolved CodeLens.
func (c *Client) CodeLensResolve(ctx context.Context, lens CodeLens) (*CodeLens, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, "codeLens/resolve", lens, &raw); err != nil {
		return nil, err
	}
	if isEmptyOrNullJSON(raw) {
		return &lens, nil
	}
	var resolved CodeLens
	if err := json.Unmarshal(raw, &resolved); err != nil {
		return nil, err
	}
	return &resolved, nil
}
