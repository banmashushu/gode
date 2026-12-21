package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gode/pkg/godeplugin"
)

const (
	defaultRPCTimeout    = 30 * time.Second
	shutdownGraceTimeout = 1500 * time.Millisecond
	stderrRingCapacity   = 1000
	crashWindow          = 60 * time.Second
	maxCrashesInWindow   = 3
)

// InstanceState describes the lifecycle state of one running plugin host instance.
type InstanceState string

const (
	StateStopped  InstanceState = "stopped"
	StateStarting InstanceState = "starting"
	StateRunning  InstanceState = "running"
	StateFaulted  InstanceState = "faulted" // tripped circuit breaker
)

// PluginSource indicates where a discovered plugin came from.
type PluginSource string

const (
	SourceInstalled PluginSource = "installed" // ~/.config/gode/plugins/<id>
	SourceDev       PluginSource = "dev"       // cfg.Plugins.DevPluginDirs
	SourceBundled   PluginSource = "bundled"   // <app>/plugins/<id>
)

type rpcPending struct {
	ch chan rpcResult
}

type rpcResult struct {
	raw json.RawMessage
	err error
}

var errInstanceRetired = errors.New("plugin instance has been retired")

// Instance supervises one out-of-process stdio-rpc plugin subprocess.
type Instance struct {
	recentRPC    []RPCSample
	waiters      atomic.Int32
	exitCategory string
	debugAttach  bool
	privateHome  string
	invalidate   func(*exec.Cmd, godeplugin.Invalidation) bool
	Manifest     godeplugin.Manifest
	Dir          string
	Source       PluginSource

	onNotify         func(pluginID string, n godeplugin.HostNotifyParams)
	onPersistState   func(pluginID string, st godeplugin.HostPersistStateParams)
	postNotification func(func()) // optional scheduler, set before publication
	authorizeStart   func() error // set by Manager before publishing the instance
	pinStart         func() (func(), error)
	retired          atomic.Bool

	lifecycleMu   sync.Mutex
	mu            sync.Mutex
	state         InstanceState
	lastErr       string
	statusText    string
	connected     bool
	capabilities  []string
	providers     map[string]godeplugin.SurfaceOptions
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	writer        chan struct{} // serialize frames, with deadlines for queued calls
	pending       map[int64]*rpcPending
	nextID        atomic.Int64
	stderrLines   []string
	crashTimes    []time.Time
	cachedTools   []godeplugin.MCPToolDef
	toolsLoaded   bool
	extraEnv      []string
	overrideCmd   string   // test/override hook
	overrideArgs  []string // test/override hook
	initParamsFn  func() godeplugin.InitParams
	shutdownDone  chan struct{}
	stoppingClean bool
	initCancel    context.CancelFunc
}

func (p *Instance) cancelInit() {
	p.mu.Lock()
	cancel := p.initCancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// retire invalidates outstanding references during a catalog swap. The
// manager stops the process separately, after releasing its catalog lock.
func (p *Instance) retire() {
	p.retired.Store(true)
	p.cancelInit()
}

// Capabilities returns the exact versions agreed for the current process.
func (p *Instance) Capabilities() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retired.Load() || p.state != StateRunning || p.stoppingClean {
		return nil
	}
	return append([]string(nil), p.capabilities...)
}

func (p *Instance) providerCapabilities(ref ExtensionRef) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.providerCapabilitiesLocked(ref)
}

// The process-wide capability union is not proof that this particular
// provider registered a renderer or even exists. Older peers omit the
// inventory and continue to validate the binding on surface/open.
func (p *Instance) providerCapabilitiesLocked(ref ExtensionRef) []string {
	if p.retired.Load() || p.state != StateRunning || p.stoppingClean {
		return nil
	}
	caps := slices.Clone(p.capabilities)
	if !slices.Contains(caps, godeplugin.CapabilityProviders) {
		return slices.DeleteFunc(caps, func(c string) bool {
			switch c {
			case godeplugin.CapabilityWidgets, godeplugin.CapabilityCanvas, godeplugin.CapabilityBitmap, godeplugin.CapabilityBitmapSHM:
				return true
			}
			return false
		})
	}
	provider, ok := p.providers[ref.ID]
	if !ok || provider.Panel != (ref.Point == "panels") {
		return nil
	}
	return slices.DeleteFunc(caps, func(c string) bool {
		switch c {
		case godeplugin.CapabilityNative:
			return !provider.Native
		case godeplugin.CapabilityWebView:
			return !provider.WebView
		case godeplugin.CapabilityGrid:
			return !provider.Grid || !provider.Native
		case godeplugin.CapabilityWidgets:
			return !provider.Widgets || !provider.Native
		case godeplugin.CapabilityCanvas:
			return !provider.Canvas || !provider.Native
		case godeplugin.CapabilityBitmap:
			return !provider.Bitmap || !provider.Native
		case godeplugin.CapabilityBitmapSHM:
			return !provider.BitmapSHM || !provider.Bitmap || !provider.Native
		}
		return false
	})
}

func (p *Instance) checkAccess() error {
	if p.retired.Load() {
		return errInstanceRetired
	}
	if p.authorizeStart != nil {
		return p.authorizeStart()
	}
	return nil
}

// The command pointer identifies one process generation. A restart can
// publish a new generation before a slow reader finishes draining the old one.
func (p *Instance) activeLocked(cmd *exec.Cmd) bool {
	return p.cmd == cmd && !p.stoppingClean && !p.retired.Load()
}

// NewInstance constructs an unstarted Instance for manifest located in dir.
func NewInstance(m godeplugin.Manifest, dir string, src PluginSource, initFn func() godeplugin.InitParams, onNotify func(string, godeplugin.HostNotifyParams)) *Instance {
	return &Instance{
		Manifest:     m,
		Dir:          dir,
		Source:       src,
		state:        StateStopped,
		pending:      make(map[int64]*rpcPending),
		writer:       make(chan struct{}, 1),
		initParamsFn: initFn,
		onNotify:     onNotify,
	}
}

// SetPersistStateHandler wires a callback invoked when the plugin sends host/persistState.
func (p *Instance) SetPersistStateHandler(fn func(string, godeplugin.HostPersistStateParams)) {
	p.mu.Lock()
	p.onPersistState = fn
	p.mu.Unlock()
}

// SetTestCommand overrides the plugin executable, args, and extra env vars for tests.
func (p *Instance) SetTestCommand(cmd string, args, extraEnv []string) {
	p.mu.Lock()
	p.overrideCmd = cmd
	p.overrideArgs = append([]string(nil), args...)
	p.extraEnv = append([]string(nil), extraEnv...)
	p.mu.Unlock()
}

// State returns the current lifecycle state and last error message.
func (p *Instance) State() (InstanceState, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.privateHome != "" && p.lastErr != "" {
		return p.state, p.exitCategory
	}
	return p.state, p.lastErr
}

// StatusInfo returns the plugin's status text and connected flag from initialize/views.
func (p *Instance) StatusInfo() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statusText, p.connected
}

// Logs returns a copy of captured stderr lines (ring buffer up to 1000 lines).
func (p *Instance) Logs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.stderrLines))
	copy(out, p.stderrLines)
	return out
}

// ResetCircuitBreaker clears crash history so the user can manually retry starting a faulted plugin.
func (p *Instance) ResetCircuitBreaker() {
	p.mu.Lock()
	p.crashTimes = nil
	if p.state == StateFaulted {
		p.state = StateStopped
		p.lastErr = ""
	}
	p.mu.Unlock()
}

func (p *Instance) appendLog(line string) {
	if p.privateHome != "" {
		return
	} // A developer process can echo a file or secret on stderr.
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	p.mu.Lock()
	if len(p.stderrLines) >= stderrRingCapacity {
		copy(p.stderrLines, p.stderrLines[1:])
		p.stderrLines[len(p.stderrLines)-1] = line
	} else {
		p.stderrLines = append(p.stderrLines, line)
	}
	p.mu.Unlock()
}

// EnsureStarted lazily launches the subprocess and runs plugin/initialize if not already running.
func (p *Instance) EnsureStarted(ctx context.Context) error {
	if err := p.checkAccess(); err != nil {
		return err
	}
	if p.Manifest.Runtime.Kind != "stdio-rpc" {
		return nil
	}
	p.mu.Lock()
	if p.state == StateRunning && p.cmd != nil {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()

	if p.retired.Load() {
		return errInstanceRetired
	}
	p.mu.Lock()
	if p.state == StateRunning && p.cmd != nil {
		p.mu.Unlock()
		return nil
	}
	if p.state == StateFaulted {
		errMsg := p.lastErr
		p.mu.Unlock()
		return fmt.Errorf("插件 %s 连续崩溃已熔断，请在设置中查看日志并手动重启: %s", p.Manifest.ID, errMsg)
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.state = StateStarting
	p.exitCategory = ""
	p.capabilities = nil
	p.providers = nil
	p.lastErr = ""
	p.stoppingClean = false
	p.mu.Unlock()

	if err := p.startLocked(ctx); err != nil {
		p.mu.Lock()
		p.exitCategory = "initialization-" + outcome(err)
		if errors.Is(err, errInstanceRetired) {
			if p.state == StateStarting {
				p.state = StateStopped
			}
		} else if p.state != StateFaulted {
			p.recordCrashLocked(err.Error())
		} else {
			p.lastErr = err.Error()
		}
		p.mu.Unlock()
		return err
	}
	return nil
}

func (p *Instance) recordCrashLocked(reason string) {
	now := time.Now()
	cutoff := now.Add(-crashWindow)
	kept := p.crashTimes[:0]
	for _, ts := range p.crashTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	p.crashTimes = kept
	p.lastErr = reason
	if len(kept) >= maxCrashesInWindow {
		p.state = StateFaulted
	} else {
		p.state = StateStopped
	}
}

// Extensions get the runtime paths and locale needed to launch a local
// program. Keep arbitrary shell variables, cloud credentials and workspace
// metadata out of the child. This is hygiene, not a system sandbox.
func extensionEnvironment(environ []string) []string {
	env := make([]string, 0, 16)
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(key) {
		case "HOME", "PATH", "TMP", "TEMP", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ",
			"SYSTEMROOT", "WINDIR", "PATHEXT", "COMSPEC", "USERPROFILE", "LOCALAPPDATA", "APPDATA":
			env = append(env, entry)
		}
	}
	return env
}

func (p *Instance) startLocked(ctx context.Context) error {
	if p.pinStart != nil {
		unpin, err := p.pinStart()
		if err != nil {
			return err
		}
		defer unpin()
	}
	p.mu.Lock()
	exePath, args, extraEnv := p.overrideCmd, p.overrideArgs, p.extraEnv
	p.mu.Unlock()
	if exePath == "" {
		var err error
		exePath, err = ResolveEntry(p.Manifest, p.Dir, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return err
		}
		args = append([]string(nil), p.Manifest.Runtime.Args...)
	}

	cmd := exec.Command(exePath, args...)
	cmd.Dir = p.Dir
	cmd.WaitDelay = 500 * time.Millisecond
	if p.privateHome != "" {
		cmd.Env = developmentEnvironment(cmd.Environ(), p.privateHome, p.debugAttach)
	} else if p.Manifest.Contributes.HasExtensions() {
		cmd.Env = append(extensionEnvironment(cmd.Environ()), extraEnv...)
	} else if len(extraEnv) > 0 {
		cmd.Env = append(cmd.Environ(), extraEnv...)
	}
	configureCmdProcGroup(cmd)

	if p.retired.Load() {
		return errInstanceRetired
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start plugin %s: %w", p.Manifest.ID, err)
	}

	doneCh := make(chan struct{})
	stderrDone := make(chan struct{})
	p.mu.Lock()
	p.cmd = cmd
	p.stdin = stdin
	p.pending = make(map[int64]*rpcPending)
	p.shutdownDone = doneCh
	p.toolsLoaded = false
	p.cachedTools = nil
	p.mu.Unlock()

	go func() {
		defer close(stderrDone)
		p.stderrLoop(stderr)
	}()
	go p.readLoop(stdout, stdin, cmd, stderrDone, doneCh)

	// Perform plugin/initialize handshake with a dedicated budget so a short
	// caller timeout (or slow Keychain lookup in initParamsFn) cannot abort
	// initialization and falsely trip the crash circuit breaker, while Stop()
	// and retire() can still cancel a hanging handshake immediately.
	initParams := godeplugin.InitParams{ProtocolVersion: godeplugin.ProtocolVersion}
	if p.initParamsFn != nil {
		initParams = p.initParamsFn()
	}
	initCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	p.mu.Lock()
	if p.retired.Load() {
		p.mu.Unlock()
		cancel()
		p.abortStartLocked(cmd, stdin, doneCh)
		return errInstanceRetired
	}
	p.initCancel = cancel
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.initCancel = nil
		p.mu.Unlock()
		cancel()
	}()
	var initRes godeplugin.InitResult
	if err := p.callRaw(initCtx, godeplugin.MethodInitialize, initParams, &initRes, nil); err != nil {
		p.abortStartLocked(cmd, stdin, doneCh)
		return fmt.Errorf("initialize plugin %s: %w", p.Manifest.ID, err)
	}

	// A missing version is accepted only for legacy v1 functionality.
	var capabilities []string
	switch initRes.ProtocolVersion {
	case 0:
	case godeplugin.ProtocolVersion:
		capabilities = godeplugin.NegotiateCapabilities(initParams.HostCapabilities, initRes.Capabilities)
	default:
		p.abortStartLocked(cmd, stdin, doneCh)
		return fmt.Errorf("initialize plugin %s: unsupported protocol version %d", p.Manifest.ID, initRes.ProtocolVersion)
	}
	p.mu.Lock()
	if p.cmd != cmd {
		p.mu.Unlock()
		return fmt.Errorf("plugin %s exited during initialization", p.Manifest.ID)
	}
	if p.retired.Load() {
		p.mu.Unlock()
		p.abortStartLocked(cmd, stdin, doneCh)
		return errInstanceRetired
	}
	p.state = StateRunning
	p.capabilities = capabilities
	p.providers = initRes.SurfaceProviders
	if p.privateHome == "" {
		p.statusText = initRes.StatusText
	}
	p.connected = initRes.Connected
	p.lastErr = ""
	p.mu.Unlock()
	return nil
}

func (p *Instance) stderrLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for sc.Scan() {
		p.appendLog(sc.Text())
	}
}

func (p *Instance) receiveNotification(cmd *exec.Cmd, method string, params json.RawMessage) {
	var n *godeplugin.HostNotifyParams
	var st *godeplugin.HostPersistStateParams
	switch method {
	case godeplugin.MethodSurfaceInvalidate:
		if p.invalidate == nil || len(params) > 4096 {
			return
		}
		var request godeplugin.Invalidation
		var fields struct{ Revision *uint64 }
		if json.Unmarshal(params, &fields) == nil && fields.Revision != nil && json.Unmarshal(params, &request) == nil {
			p.invalidate(cmd, request)
		}
		return
	case godeplugin.MethodHostNotify:
		if p.onNotify == nil || json.Unmarshal(params, &n) != nil || n == nil {
			return
		}
	case godeplugin.MethodHostPersistState:
		if p.privateHome != "" || json.Unmarshal(params, &st) != nil || st == nil {
			return
		}
	default:
		return
	}

	// A UI queue can outlive the sending process. Check its identity at
	// delivery too, before changing status or invoking any application code.
	deliver := func() {
		p.mu.Lock()
		if !p.activeLocked(cmd) {
			p.mu.Unlock()
			return
		}
		if st != nil {
			if st.StatusText != "" {
				p.statusText = st.StatusText
			}
			if st.Connected != nil {
				p.connected = *st.Connected
			}
		}
		cb := p.onPersistState
		p.mu.Unlock()
		if n != nil {
			p.onNotify(p.Manifest.ID, *n)
		} else if cb != nil {
			cb(p.Manifest.ID, *st)
		}
	}
	if p.postNotification == nil {
		deliver()
		return
	}
	p.mu.Lock()
	active := p.activeLocked(cmd)
	p.mu.Unlock()
	if active {
		p.postNotification(deliver)
	}
}

func (p *Instance) readLoop(r io.Reader, stdin io.WriteCloser, cmd *exec.Cmd, stderrDone, doneCh chan struct{}) {
	defer close(doneCh)
	br := bufio.NewReaderSize(r, 64*1024)
	var readErr error
	for {
		raw, err := godeplugin.ReadMessage(br)
		if err != nil {
			readErr = err
			break
		}
		// Keep field presence: method:"" is still a method, error:null
		// cannot accompany a result, and result:null is a valid response.
		var msg struct {
			JSONRPC                           string
			ID, Method, Params, Result, Error json.RawMessage
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			p.appendLog("host: invalid JSON-RPC message: " + err.Error())
			continue
		}
		if msg.JSONRPC != "2.0" {
			continue
		}
		// Only the host issues requests. Never let an inbound method take
		// a pending slot, even when it carries a matching request ID.
		if msg.Method != nil {
			var method string
			if msg.ID == nil && msg.Result == nil && msg.Error == nil && json.Unmarshal(msg.Method, &method) == nil {
				p.receiveNotification(cmd, method, msg.Params)
			}
			continue
		}
		// A response has exactly one of result (including null) or error.
		if msg.Params != nil || (msg.Result == nil) == (msg.Error == nil) {
			continue
		}
		id, err := parseRPCID(msg.ID)
		if err != nil {
			continue
		}
		res := rpcResult{raw: msg.Result}
		if msg.Error != nil {
			var rpcErr struct {
				Code    *int
				Message *string
			}
			if json.Unmarshal(msg.Error, &rpcErr) != nil || rpcErr.Code == nil || rpcErr.Message == nil {
				continue
			}
			res.err = &godeplugin.RPCError{Code: *rpcErr.Code, Message: *rpcErr.Message}
		}
		p.mu.Lock()
		if pend := p.pending[id]; p.cmd == cmd && pend != nil {
			delete(p.pending, id)
			pend.ch <- res
		}
		p.mu.Unlock()
	}

	// If framing broke while process is still alive, terminate it before Wait so we never deadlock.
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		if stdin != nil {
			_ = stdin.Close()
		}
		killCmdProcGroup(cmd)
	}
	// Drain stderr before Wait to satisfy os/exec.Cmd.StderrPipe contract.
	select {
	case <-stderrDone:
	case <-time.After(500 * time.Millisecond):
	}
	waitErr := cmd.Wait()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != cmd {
		return
	}
	errReason := "plugin process exited"
	if waitErr != nil {
		errReason = fmt.Sprintf("plugin process exited: %v", waitErr)
	} else if readErr != nil && !errors.Is(readErr, io.EOF) {
		errReason = fmt.Sprintf("plugin read error: %v", readErr)
	}
	p.clearProcessLocked(errors.New(errReason))
	p.exitCategory = "process-exit"
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		p.exitCategory = "transport-error"
	}
	if waitErr != nil {
		var exit *exec.ExitError
		if errors.As(waitErr, &exit) {
			p.exitCategory = fmt.Sprintf("exit %d", exit.ExitCode())
		}
	}
	if p.stoppingClean {
		p.exitCategory = "stopped"
		p.state = StateStopped
	} else if p.state == StateRunning {
		// Post-initialize unexpected crash; startup crashes are accounted by EnsureStarted.
		p.recordCrashLocked(errReason)
	}
}

func (p *Instance) clearProcessLocked(reason error) {
	for id, pend := range p.pending {
		pend.ch <- rpcResult{err: reason}
		delete(p.pending, id)
	}
	p.cmd = nil
	p.providers = nil
	p.stdin = nil
	p.capabilities = nil
	p.toolsLoaded = false
	p.cachedTools = nil
}

func (p *Instance) abortStartLocked(cmd *exec.Cmd, stdin io.WriteCloser, doneCh chan struct{}) {
	if stdin != nil {
		_ = stdin.Close()
	}
	killCmdProcGroup(cmd)
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(500 * time.Millisecond):
		}
	}
	p.mu.Lock()
	if p.cmd == cmd {
		p.clearProcessLocked(errors.New("plugin initialization aborted"))
	}
	p.mu.Unlock()
}

func parseRPCID(raw json.RawMessage) (int64, error) {
	s := strings.TrimSpace(string(raw))
	s = strings.Trim(s, `"`)
	return strconv.ParseInt(s, 10, 64)
}

// Call invokes a JSON-RPC method on the plugin, lazily starting it first.
func (p *Instance) Call(ctx context.Context, method string, params any, out any) error {
	return p.call(ctx, method, params, out, nil)
}

func (p *Instance) call(ctx context.Context, method string, params any, out any, applyLocked func()) error {
	if err := p.EnsureStarted(ctx); err != nil {
		return err
	}
	return p.callRaw(ctx, method, params, out, applyLocked)
}

// applyLocked commits process-local state under p.mu after decoding a response
// and verifying that the same process is still in charge.
func (p *Instance) callRaw(ctx context.Context, method string, params any, out any, applyLocked func()) error {
	return p.callProcess(ctx, nil, method, params, out, applyLocked)
}

// A surface belongs to one subprocess. It must never be restarted or rebound
// by an ordinary RPC, even when the same Instance is used after a crash.
func (p *Instance) callProcess(ctx context.Context, expected *exec.Cmd, method string, params any, out any, applyLocked func()) (callError error) {
	started := time.Now()
	defer func() { p.recordRPC(method, started, callError) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRPCTimeout)
		defer cancel()
	}

	id := p.nextID.Add(1)
	pend := &rpcPending{ch: make(chan rpcResult, 1)}

	p.mu.Lock()
	cmd := p.cmd
	p.mu.Unlock()
	if expected != nil && cmd != expected {
		return errInstanceRetired
	}

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	req := godeplugin.RPCMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage(strconv.FormatInt(id, 10)),
		Method:  method,
		Params:  rawParams,
	}

	// Encoding and waiting for the writer can both outlive this process.
	// Register the call only when it is ready to go to that same process.
	p.waiters.Add(1)
	select {
	case p.writer <- struct{}{}:
	case <-ctx.Done():
		p.waiters.Add(-1)
		return ctx.Err()
	}
	p.waiters.Add(-1)
	if err := ctx.Err(); err != nil {
		<-p.writer
		return err
	}
	p.mu.Lock()
	shutdown := p.stoppingClean && method == godeplugin.MethodShutdown
	stdin := p.stdin
	if stdin == nil || p.cmd != cmd || (!shutdown && (p.stoppingClean || p.retired.Load())) {
		p.mu.Unlock()
		<-p.writer
		return fmt.Errorf("plugin %s is not running", p.Manifest.ID)
	}
	p.pending[id] = pend
	p.mu.Unlock()
	writeErr := p.writeFrame(ctx, cmd, stdin, req)
	<-p.writer
	if writeErr != nil {
		p.removePending(id)
		return fmt.Errorf("write rpc %s to %s: %w", method, p.Manifest.ID, writeErr)
	}

	select {
	case <-ctx.Done():
		p.removePending(id)
		if expected != nil {
			go p.cancelSurfaceCall(cmd, id)
		}
		return fmt.Errorf("plugin %s rpc %s: %w", p.Manifest.ID, method, ctx.Err())
	case res := <-pend.ch:
		if res.err != nil {
			return res.err
		}
		if expected != nil {
			if err := validateEditorReply(method, res.raw); err != nil {
				return err
			}
		}
		if out != nil && len(res.raw) > 0 && string(res.raw) != "null" {
			if err := json.Unmarshal(res.raw, out); err != nil {
				return fmt.Errorf("decode rpc %s response: %w", method, err)
			}
		}
		if !shutdown {
			p.mu.Lock()
			defer p.mu.Unlock()
			if !p.activeLocked(cmd) {
				return fmt.Errorf("plugin %s rpc %s: process is no longer active", p.Manifest.ID, method)
			}
			if applyLocked != nil {
				applyLocked()
			}
		}
		return nil
	}
}

// A hung child may stop reading in the middle of a frame. The stream cannot
// be reused in that case. Bound the write itself as well as the reply wait.
func (p *Instance) writeFrame(ctx context.Context, cmd *exec.Cmd, stdin io.Writer, msg godeplugin.RPCMessage) error {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		// A canceled tab must not take down other documents just because
		// one small frame was in the middle of being encoded or written.
		select {
		case <-done:
			return
		case <-time.After(250 * time.Millisecond):
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if cmd != nil && cmd.Process != nil && p.cmd == cmd {
			killCmdProcGroup(cmd)
		}
	})
	err := godeplugin.WriteMessage(stdin, msg)
	close(done)
	stop()
	return err
}

func (p *Instance) cancelSurfaceCall(cmd *exec.Cmd, id int64) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
	defer cancel()
	select {
	case p.writer <- struct{}{}:
		defer func() { <-p.writer }()
	case <-ctx.Done():
		return
	}
	p.mu.Lock()
	stdin, active := p.stdin, p.activeLocked(cmd)
	p.mu.Unlock()
	if !active || stdin == nil {
		return
	}
	params, _ := json.Marshal(map[string]int64{"id": id})
	_ = p.writeFrame(ctx, cmd, stdin, godeplugin.RPCMessage{JSONRPC: "2.0", Method: godeplugin.MethodCancelRequest, Params: params})
}

func (p *Instance) removePending(id int64) {
	p.mu.Lock()
	delete(p.pending, id)
	p.mu.Unlock()
}

// Stop gracefully shuts down the plugin subprocess with a bounded timeout,
// falling back to killing the process group so no orphan processes remain.
func (p *Instance) Stop() error {
	p.cancelInit()
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()

	p.mu.Lock()
	cmd := p.cmd
	stdin := p.stdin
	doneCh := p.shutdownDone
	if cmd == nil {
		p.state = StateStopped
		p.mu.Unlock()
		return nil
	}
	p.stoppingClean = true
	p.mu.Unlock()

	// Best-effort plugin/shutdown RPC.
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
	if err := p.callRaw(shutCtx, godeplugin.MethodShutdown, nil, nil, nil); errors.Is(err, context.DeadlineExceeded) {
		killCmdProcGroup(cmd)
	}
	cancel()

	if stdin != nil {
		_ = stdin.Close()
	}

	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(shutdownGraceTimeout):
			killCmdProcGroup(cmd)
			select {
			case <-doneCh:
			case <-time.After(500 * time.Millisecond):
			}
		}
	} else {
		killCmdProcGroup(cmd)
	}

	p.mu.Lock()
	if p.cmd == cmd {
		p.state = StateStopped
		p.clearProcessLocked(errors.New("plugin stopped"))
	}
	p.mu.Unlock()
	return nil
}

// PushConfig sends updated config + secrets if the plugin is already running.
func (p *Instance) PushConfig(ctx context.Context, cfg, sec map[string]string) error {
	if err := p.checkAccess(); err != nil {
		return err
	}
	p.mu.Lock()
	running := p.state == StateRunning
	p.mu.Unlock()
	if !running {
		return nil
	}
	return p.callRaw(ctx, godeplugin.MethodConfigChanged, godeplugin.ConfigChangedParams{
		Config:  cfg,
		Secrets: sec,
	}, nil, nil)
}

// TestConnection invokes plugin/testConnection.
func (p *Instance) TestConnection(ctx context.Context) (godeplugin.TestConnectionResult, error) {
	var res godeplugin.TestConnectionResult
	err := p.call(ctx, godeplugin.MethodTestConn, nil, &res, func() {
		p.connected = res.OK
		if res.Account != "" {
			p.statusText = res.Account
		}
	})
	return res, err
}

// QueryView invokes view/query.
func (p *Instance) QueryView(ctx context.Context, params godeplugin.ViewQueryParams) (godeplugin.ViewQueryResult, error) {
	var res godeplugin.ViewQueryResult
	err := p.call(ctx, godeplugin.MethodViewQuery, params, &res, func() {
		if res.StatusText != "" {
			p.statusText = res.StatusText
		}
	})
	return res, err
}

// OpenDocument invokes document/open.
func (p *Instance) OpenDocument(ctx context.Context, params godeplugin.DocumentOpenParams) (godeplugin.DocumentView, error) {
	var res godeplugin.DocumentView
	err := p.Call(ctx, godeplugin.MethodDocumentOpen, params, &res)
	return res, err
}

// ResolveAsset invokes asset/resolve.
func (p *Instance) ResolveAsset(ctx context.Context, rawURL string) (godeplugin.AssetResolveResult, error) {
	var res godeplugin.AssetResolveResult
	err := p.Call(ctx, godeplugin.MethodAssetResolve, godeplugin.AssetResolveParams{URL: rawURL}, &res)
	return res, err
}

// ExecuteAction invokes action/execute.
func (p *Instance) ExecuteAction(ctx context.Context, params godeplugin.ActionExecuteParams) (godeplugin.ActionExecuteResult, error) {
	var res godeplugin.ActionExecuteResult
	err := p.Call(ctx, godeplugin.MethodActionExecute, params, &res)
	return res, err
}

func cloneMCPTools(tools []godeplugin.MCPToolDef) []godeplugin.MCPToolDef {
	out := slices.Clone(tools)
	for i := range out {
		out[i].InputSchema = slices.Clone(out[i].InputSchema)
	}
	return out
}

// ListMCPTools invokes mcp/listTools and caches the tool declarations per process lifecycle.
func (p *Instance) ListMCPTools(ctx context.Context) ([]godeplugin.MCPToolDef, error) {
	if err := p.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.toolsLoaded && p.state == StateRunning {
		out := cloneMCPTools(p.cachedTools)
		p.mu.Unlock()
		return out, nil
	}
	p.mu.Unlock()

	var res godeplugin.MCPListToolsResult
	err := p.callRaw(ctx, godeplugin.MethodMCPListTools, nil, &res, func() {
		p.cachedTools = cloneMCPTools(res.Tools)
		p.toolsLoaded = true
	})
	if err != nil {
		return nil, err
	}
	return res.Tools, nil
}

// CallMCPTool invokes mcp/callTool.
func (p *Instance) CallMCPTool(ctx context.Context, name string, args json.RawMessage) (godeplugin.MCPToolCallResult, error) {
	var res godeplugin.MCPToolCallResult
	err := p.Call(ctx, godeplugin.MethodMCPCallTool, godeplugin.MCPToolCallParams{
		Name:      name,
		Arguments: args,
	}, &res)
	return res, err
}
