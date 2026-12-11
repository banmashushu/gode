package dap

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// LaunchConfig configures a Delve DAP debug session (launch or attach).
type LaunchConfig struct {
	Mode        string            `json:"mode"`                  // "debug" (default), "test", or "attach"
	Program     string            `json:"program"`               // package path or dir (default ".")
	ProcessID   int               `json:"process_id,omitempty"`  // target PID when Mode == "attach"
	Args        []string          `json:"args,omitempty"`        // program args (e.g. ["-test.run", "^TestFoo$"])
	Env         map[string]string `json:"env,omitempty"`         // optional environment variables
	WorkDir     string            `json:"work_dir,omitempty"`    // optional working directory override
	BuildFlags  string            `json:"build_flags,omitempty"` // extra go build flags (e.g. "-mod=readonly")
	StopOnEntry bool              `json:"stop_on_entry,omitempty"`
}

// BreakpointSpec is a source breakpoint sent to Delve.
type BreakpointSpec struct {
	Line      int    `json:"line"`
	Condition string `json:"condition,omitempty"`
}

// Goroutine represents a Go goroutine / DAP thread.
type Goroutine struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// StackFrame represents one frame in a paused call stack.
type StackFrame struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	RelPath string `json:"rel_path"`
	Line    int    `json:"line"`
	Col     int    `json:"col"`
}

// Variable represents a local variable, argument, or struct field.
type Variable struct {
	Name         string `json:"name"`
	Value        string `json:"value"`
	Type         string `json:"type,omitempty"`
	EvaluateName string `json:"evaluate_name,omitempty"`
	Ref          int    `json:"variables_reference,omitempty"`
}

// Snapshot is an immutable view of the active debug session for GUI and MCP.
type Snapshot struct {
	State           string       `json:"state"` // "idle", "starting", "running", "paused", "exited", "error"
	Mode            string       `json:"mode,omitempty"`
	Program         string       `json:"program,omitempty"`
	Error           string       `json:"error,omitempty"`
	StopReason      string       `json:"stop_reason,omitempty"`
	StoppedThreadID int          `json:"stopped_thread_id,omitempty"`
	CurrentPath     string       `json:"current_path,omitempty"`
	CurrentRelPath  string       `json:"current_rel_path,omitempty"`
	CurrentLine     int          `json:"current_line,omitempty"`
	Goroutines      []Goroutine  `json:"goroutines,omitempty"`
	Stack           []StackFrame `json:"stack,omitempty"`
	Variables       []Variable   `json:"variables,omitempty"`
	Output          []string     `json:"output,omitempty"`
	OutputSeq       uint64       `json:"output_seq,omitempty"`
}

type dapMessage struct {
	Seq        int             `json:"seq"`
	Type       string          `json:"type"` // "request", "response", "event"
	Command    string          `json:"command,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	RequestSeq int             `json:"request_seq,omitempty"`
	Success    bool            `json:"success,omitempty"`
	Message    string          `json:"message,omitempty"`
	Body       json.RawMessage `json:"body,omitempty"`
	Event      string          `json:"event,omitempty"`
}

type pendingResp struct {
	body json.RawMessage
	err  error
}

// Client manages a single Delve DAP debug session over TCP.
type Client struct {
	rootDir string
	// tempDir is this session's private directory holding the built debug binary
	// (tempBin); Close removes it wholesale.
	tempDir string
	tempBin string
	cmd     *exec.Cmd
	conn    net.Conn
	reader  *bufio.Reader

	writeMu sync.Mutex
	nextSeq atomic.Int64

	pendingMu sync.Mutex
	pending   map[int]chan pendingResp

	initializedCh chan struct{}
	initOnce      sync.Once

	stateMu sync.RWMutex
	snap    Snapshot
	// stopSeq increments each time the debuggee pauses or exits (guarded by stateMu) so
	// resume requests can tell whether a stop already landed while they were in flight.
	stopSeq uint64
	// resumeSeq increments before every execution request (guarded by stateMu) so a
	// paused-state refresh that started before the resume is discarded as stale.
	resumeSeq uint64

	// attached reports an attach session: the debuggee is not ours, so disconnect
	// detaches from it instead of terminating it.
	attached bool

	onChange func(Snapshot)
	closing  atomic.Bool
	closed   atomic.Bool
	done     chan struct{}
}

// Start launches `dlv dap`, connects over TCP, sets initial breakpoints, and starts execution.
func Start(ctx context.Context, rootDir string, cfg LaunchConfig, breakpoints map[string][]BreakpointSpec, onChange func(Snapshot)) (*Client, error) {
	return StartWithBreakpoints(ctx, rootDir, cfg, func() map[string][]BreakpointSpec { return breakpoints }, onChange)
}

// StartWithBreakpoints is Start with the initial breakpoints read lazily: breakpoints is
// called once Delve has built the program, right before configurationDone, so edits
// made while it was still compiling take effect.
func StartWithBreakpoints(ctx context.Context, rootDir string, cfg LaunchConfig, breakpoints func() map[string][]BreakpointSpec, onChange func(Snapshot)) (*Client, error) {
	adapter, err := connectAdapter(ctx, rootDir, cfg, onChange)
	if err != nil {
		return nil, err
	}
	return adapter.launch(ctx, breakpoints)
}

// A connected adapter is still starting until its launch handshake completes.
// Keep the connection setup separate from building and configuring the debuggee.
type connectedAdapter struct {
	client     *Client
	config     LaunchConfig
	stderrTail func() string
}

func connectAdapter(ctx context.Context, rootDir string, cfg LaunchConfig, onChange func(Snapshot)) (*connectedAdapter, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	dlvPath, err := findDlv()
	if err != nil {
		return nil, err
	}

	if cfg.Mode == "" {
		cfg.Mode = "debug"
	}
	if cfg.Mode != "attach" && cfg.ProcessID <= 0 {
		cfg.Program = normalizeProgram(absRoot, cfg.Program)
	}

	cmd := exec.Command(dlvPath, "dap", "--listen=127.0.0.1:0", "--check-go-version=false")
	cmd.Dir = absRoot
	extraPathDirs := []string{filepath.Dir(dlvPath)}
	if goBin := findGoBinary(); goBin != "" {
		extraPathDirs = append(extraPathDirs, filepath.Dir(goBin))
	}
	cmd.Env = ensurePathInEnv(os.Environ(), extraPathDirs...)
	startInOwnProcessGroup(cmd)
	cmd.WaitDelay = 500 * time.Millisecond

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("dlv stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("dlv stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start dlv dap: %w", err)
	}

	// Capture dlv stderr from byte 0 so startup/build failures and target stderr
	// are never lost. Once Client is constructed we also forward lines to its
	// live Snapshot.Output.
	var (
		clientMu    sync.Mutex
		liveClient  *Client
		stderrMu    sync.Mutex
		stderrLines []string
	)
	recordPipeLine := func(line string, isStderr bool) {
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			return
		}
		if isStderr {
			stderrMu.Lock()
			stderrLines = append(stderrLines, trimmed)
			if len(stderrLines) > 80 {
				stderrLines = stderrLines[len(stderrLines)-80:]
			}
			stderrMu.Unlock()
		}
		clientMu.Lock()
		lc := liveClient
		clientMu.Unlock()
		if lc != nil {
			lc.appendOutput(trimmed)
		}
	}
	getStderrTail := func() string {
		stderrMu.Lock()
		defer stderrMu.Unlock()
		if len(stderrLines) == 0 {
			return ""
		}
		start := 0
		if len(stderrLines) > 12 {
			start = len(stderrLines) - 12
		}
		return strings.Join(stderrLines[start:], "\n")
	}

	go drainPipeLines(stderr, func(line string) {
		recordPipeLine(line, true)
	})

	// Read the listening address printed by dlv dap, then keep forwarding
	// subsequent stdout lines (target program output) without line-size limits.
	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		br := bufio.NewReaderSize(stdout, 32*1024)
		foundAddr := false
		for {
			line, readErr := br.ReadString('\n')
			if line != "" {
				if !foundAddr {
					if idx := strings.Index(line, "DAP server listening at:"); idx >= 0 {
						addr := strings.TrimSpace(line[idx+len("DAP server listening at:"):])
						foundAddr = true
						addrCh <- addr
					} else {
						recordPipeLine(line, false)
					}
				} else {
					recordPipeLine(line, false)
				}
			}
			if readErr != nil {
				if !foundAddr {
					errCh <- errors.New("dlv dap exited before printing listen address")
				}
				return
			}
		}
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case e := <-errCh:
		killProcessGroup(cmd)
		_ = cmd.Wait()
		if tail := getStderrTail(); tail != "" {
			return nil, fmt.Errorf("%w: %s", e, tail)
		}
		return nil, e
	case <-ctx.Done():
		killProcessGroup(cmd)
		_ = cmd.Wait()
		if tail := getStderrTail(); tail != "" {
			return nil, fmt.Errorf("%w (%s)", ctx.Err(), tail)
		}
		return nil, ctx.Err()
	}

	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		killProcessGroup(cmd)
		_ = cmd.Wait()
		return nil, fmt.Errorf("dial dlv dap %s: %w", addr, err)
	}

	// Build into a per-session directory: Close removes it wholesale, so nothing is
	// left behind whatever dlv or its `go build` managed to write before being stopped.
	var tempDir string
	if cfg.Mode != "attach" && cfg.ProcessID <= 0 {
		tempDir, err = os.MkdirTemp("", "gode-dlv-*")
		if err != nil {
			_ = conn.Close()
			killProcessGroup(cmd)
			_ = cmd.Wait()
			return nil, fmt.Errorf("create debug build dir: %w", err)
		}
	}

	c := newClient(absRoot, cfg, cmd, conn, tempDir, onChange)

	// Attach live client so subsequent dlv/target stdout & stderr stream into Snapshot.Output.
	clientMu.Lock()
	liveClient = c
	clientMu.Unlock()
	stderrMu.Lock()
	for _, sl := range stderrLines {
		c.appendOutput(sl)
	}
	stderrMu.Unlock()

	go c.readLoop()
	return &connectedAdapter{client: c, config: cfg, stderrTail: getStderrTail}, nil
}

func (a *connectedAdapter) launch(ctx context.Context, breakpoints func() map[string][]BreakpointSpec) (*Client, error) {
	c, cfg := a.client, a.config
	absRoot := c.rootDir
	// 1. initialize
	if _, err := c.request(ctx, "initialize", map[string]any{
		"clientID":                     "gode",
		"clientName":                   "Gode IDE",
		"adapterID":                    "dlv-dap",
		"linesStartAt1":                true,
		"columnsStartAt1":              true,
		"pathFormat":                   "path",
		"supportsVariableType":         true,
		"supportsRunInTerminalRequest": false,
	}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("dap initialize: %w", err)
	}

	// 2. launch or attach (async: dlv emits `initialized` event before completing)
	reqCmd := "launch"
	cwd := absRoot
	if strings.TrimSpace(cfg.WorkDir) != "" {
		if filepath.IsAbs(cfg.WorkDir) {
			cwd = cfg.WorkDir
		} else {
			cwd = filepath.Join(absRoot, cfg.WorkDir)
		}
	}
	launchArgs := map[string]any{
		"request":     "launch",
		"mode":        cfg.Mode,
		"program":     cfg.Program,
		"cwd":         cwd,
		"stopOnEntry": cfg.StopOnEntry,
	}
	if c.tempBin != "" {
		launchArgs["output"] = c.tempBin
	}
	if cfg.Mode == "attach" || cfg.ProcessID > 0 {
		reqCmd = "attach"
		launchArgs = map[string]any{
			"request":   "attach",
			"mode":      "local",
			"processId": cfg.ProcessID,
			"cwd":       cwd,
		}
	} else {
		if len(cfg.Args) > 0 {
			launchArgs["args"] = cfg.Args
		}
		if len(cfg.Env) > 0 {
			launchArgs["env"] = cfg.Env
		}
		if strings.TrimSpace(cfg.BuildFlags) != "" {
			launchArgs["buildFlags"] = strings.TrimSpace(cfg.BuildFlags)
		}
	}

	launchDone := make(chan error, 1)
	go func() {
		_, lErr := c.request(ctx, reqCmd, launchArgs)
		launchDone <- lErr
	}()

	enrichLaunchErr := func(baseErr error) error {
		detail := c.buildErrorSummary()
		if detail == "" {
			detail = a.stderrTail()
		}
		if detail != "" && !strings.Contains(baseErr.Error(), detail) {
			return fmt.Errorf("dap %s: %w\n%s", reqCmd, baseErr, detail)
		}
		return fmt.Errorf("dap %s: %w", reqCmd, baseErr)
	}

	// 3. wait for `initialized` event (or early launch failure, e.g. build error)
	launchCompleted := false
	select {
	case <-c.initializedCh:
	case lErr := <-launchDone:
		launchCompleted = true
		if lErr != nil {
			// Give DAP output events a tiny moment to drain so build errors are captured.
			time.Sleep(40 * time.Millisecond)
			errOut := enrichLaunchErr(lErr)
			_ = c.Close()
			return nil, errOut
		}
	case <-ctx.Done():
		errOut := enrichLaunchErr(ctx.Err())
		_ = c.Close()
		return nil, errOut
	}

	// 4. send initial breakpoints (read now, after the build, not at launch time)
	var initialBps map[string][]BreakpointSpec
	if breakpoints != nil {
		initialBps = breakpoints()
	}
	for filePath, specs := range initialBps {
		if len(specs) == 0 {
			continue
		}
		_ = c.SetBreakpoints(ctx, filePath, specs)
	}

	// 5. configurationDone
	if _, err := c.request(ctx, "configurationDone", nil); err != nil {
		errOut := enrichLaunchErr(err)
		_ = c.Close()
		return nil, errOut
	}
	c.markLaunched()

	// 6. await launch confirmation (only if it did not already finish in step 3)
	if !launchCompleted {
		select {
		case lErr := <-launchDone:
			if lErr != nil {
				time.Sleep(40 * time.Millisecond)
				errOut := enrichLaunchErr(lErr)
				_ = c.Close()
				return nil, errOut
			}
		case <-ctx.Done():
			errOut := enrichLaunchErr(ctx.Err())
			_ = c.Close()
			return nil, errOut
		}
	}

	c.emitChange()
	return c, nil
}

// newClient wires a Client to an established DAP connection (dlv's TCP socket in
// production, an in-memory pipe in tests). The caller starts readLoop. A non-empty
// tempDir is the session's private build directory for the debug binary.
func newClient(absRoot string, cfg LaunchConfig, cmd *exec.Cmd, conn net.Conn, tempDir string, onChange func(Snapshot)) *Client {
	var tempBin string
	if tempDir != "" {
		tempBin = filepath.Join(tempDir, "__debug_bin")
		if runtime.GOOS == "windows" {
			tempBin += ".exe"
		}
	}
	return &Client{
		rootDir:       absRoot,
		tempDir:       tempDir,
		tempBin:       tempBin,
		cmd:           cmd,
		conn:          conn,
		reader:        bufio.NewReaderSize(conn, 64*1024),
		pending:       make(map[int]chan pendingResp),
		initializedCh: make(chan struct{}),
		attached:      cfg.Mode == "attach" || cfg.ProcessID > 0,
		onChange:      onChange,
		done:          make(chan struct{}),
		// "starting" until Delve has built the program and let it run (markLaunched).
		snap: Snapshot{
			State:   "starting",
			Mode:    cfg.Mode,
			Program: cfg.Program,
		},
	}
}

// markLaunched moves a session still "starting" to "running" once configurationDone
// let the debuggee run; a stop or exit that already landed is kept as is.
func (c *Client) markLaunched() {
	c.stateMu.Lock()
	if c.snap.State == "starting" {
		c.snap.State = "running"
	}
	c.stateMu.Unlock()
}

func normalizeProgram(absRoot, program string) string {
	p := strings.TrimSpace(program)
	if p == "" {
		return "."
	}
	if filepath.IsAbs(p) {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && strings.HasSuffix(p, ".go") {
			if dirHasSiblingGoFiles(filepath.Dir(p)) {
				p = filepath.Dir(p)
			}
		}
		return filepath.Clean(p)
	}
	// If user wrote "cmd/web" without "./", check whether it exists relative to absRoot.
	cleanRel := filepath.Clean(p)
	candidate := filepath.Join(absRoot, cleanRel)
	if info, err := os.Stat(candidate); err == nil {
		if !info.IsDir() && strings.HasSuffix(cleanRel, ".go") && dirHasSiblingGoFiles(filepath.Dir(candidate)) {
			cleanRel = filepath.Dir(cleanRel)
		}
		slash := filepath.ToSlash(cleanRel)
		if slash == "." || slash == "" {
			return "."
		}
		if !strings.HasPrefix(slash, "./") && !strings.HasPrefix(slash, "../") {
			return "./" + slash
		}
		return slash
	}
	return p
}

func dirHasSiblingGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	count := 0
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}

func drainPipeLines(r io.Reader, onLine func(string)) {
	br := bufio.NewReaderSize(r, 32*1024)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			onLine(line)
		}
		if err != nil {
			return
		}
	}
}

const maxDebugOutputLines = 5000

// trimOutputLinesLocked bounds c.snap.Output in place without pinning discarded
// strings in a perpetually shifting slice backing array.
func trimOutputLinesLocked(lines []string) []string {
	if len(lines) <= maxDebugOutputLines {
		return lines
	}
	excess := len(lines) - maxDebugOutputLines
	copy(lines, lines[excess:])
	clear(lines[maxDebugOutputLines:])
	return lines[:maxDebugOutputLines]
}

// ClearOutput empties the buffered console output lines while keeping the debug
// session alive, matching IDEA/GoLand's Console "Clear All" button.
func (c *Client) ClearOutput() {
	c.stateMu.Lock()
	clear(c.snap.Output)
	c.snap.Output = nil
	c.snap.OutputSeq++
	c.stateMu.Unlock()
	c.emitChange()
}

func (c *Client) appendOutput(text string) {
	text = strings.TrimRight(text, "\r\n")
	if text == "" {
		return
	}
	lines := strings.Split(text, "\n")
	c.stateMu.Lock()
	added := false
	for _, ln := range lines {
		ln = strings.TrimRight(ln, "\r")
		if ln == "" {
			continue
		}
		c.snap.Output = append(c.snap.Output, ln)
		added = true
	}
	if added {
		c.snap.Output = trimOutputLinesLocked(c.snap.Output)
		c.snap.OutputSeq++
	}
	c.stateMu.Unlock()
	if added {
		c.emitChange()
	}
}

func (c *Client) buildErrorSummary() string {
	c.stateMu.RLock()
	out := append([]string(nil), c.snap.Output...)
	c.stateMu.RUnlock()
	var lines []string
	for _, ln := range out {
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" ||
			strings.HasPrefix(trimmed, "Type 'dlv help'") ||
			strings.HasPrefix(trimmed, "Detaching") ||
			strings.HasPrefix(trimmed, "WARNING: undefined behavior") {
			continue
		}
		lines = append(lines, trimmed)
		if len(lines) >= 8 {
			break
		}
	}
	return strings.Join(lines, "\n")
}

func findGoBinary() string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".g", "go", "bin", "go"),
		"/usr/local/go/bin/go",
		"/opt/homebrew/bin/go",
		"/usr/local/bin/go",
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func ensurePathInEnv(env []string, dirs ...string) []string {
	out := append([]string(nil), env...)
	cur := ""
	idx := -1
	for i, kv := range out {
		if strings.HasPrefix(kv, "PATH=") {
			cur = kv[len("PATH="):]
			idx = i
			break
		}
	}
	existing := filepath.SplitList(cur)
	var prepend []string
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" || d == "." {
			continue
		}
		clean := filepath.Clean(d)
		found := false
		for _, e := range existing {
			if filepath.Clean(e) == clean {
				found = true
				break
			}
		}
		for _, p := range prepend {
			if p == clean {
				found = true
				break
			}
		}
		if !found {
			prepend = append(prepend, clean)
		}
	}
	if len(prepend) == 0 {
		return out
	}
	merged := strings.Join(prepend, string(filepath.ListSeparator))
	if cur != "" {
		merged += string(filepath.ListSeparator) + cur
	}
	if idx >= 0 {
		out[idx] = "PATH=" + merged
		return out
	}
	return append(out, "PATH="+merged)
}

// ErrDelveNotFound indicates that none of the supported locations contains dlv.
var ErrDelveNotFound = errors.New("未找到 dlv (Delve) 调试器，请运行 `go install github.com/go-delve/delve/cmd/dlv@latest`")

func findDlv() (string, error) {
	if p, err := exec.LookPath("dlv"); err == nil {
		return p, nil
	}
	var candidates []string
	if gobin := strings.TrimSpace(os.Getenv("GOBIN")); gobin != "" {
		candidates = append(candidates, filepath.Join(gobin, "dlv"))
	}
	if gopath := strings.TrimSpace(os.Getenv("GOPATH")); gopath != "" {
		for _, gp := range filepath.SplitList(gopath) {
			if gp != "" {
				candidates = append(candidates, filepath.Join(gp, "bin", "dlv"))
			}
		}
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "go", "bin", "dlv"),
			filepath.Join(home, "go_path", "bin", "dlv"),
			filepath.Join(home, "gopath", "bin", "dlv"),
			filepath.Join(home, ".g", "go", "bin", "dlv"),
			filepath.Join(home, ".g", "bin", "dlv"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/bin/dlv",
		"/usr/local/bin/dlv",
	)
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	// Last resort: ask `go env GOPATH` in case GOPATH is customized in go/env.
	if goBin := findGoBinary(); goBin != "" {
		if out, err := exec.Command(goBin, "env", "GOBIN", "GOPATH").Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				for _, dir := range filepath.SplitList(strings.TrimSpace(line)) {
					if dir == "" {
						continue
					}
					for _, cand := range []string{filepath.Join(dir, "dlv"), filepath.Join(dir, "bin", "dlv")} {
						if info, err := os.Stat(cand); err == nil && !info.IsDir() {
							return cand, nil
						}
					}
				}
			}
		}
	}
	return "", ErrDelveNotFound
}

// Snapshot returns a copy of the current debug state.
func (c *Client) Snapshot() Snapshot {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	s := c.snap
	s.Goroutines = append([]Goroutine(nil), c.snap.Goroutines...)
	s.Stack = append([]StackFrame(nil), c.snap.Stack...)
	s.Variables = append([]Variable(nil), c.snap.Variables...)
	s.Output = append([]string(nil), c.snap.Output...)
	return s
}

// SetBreakpoints updates all source breakpoints for a single file.
func (c *Client) SetBreakpoints(ctx context.Context, absPath string, specs []BreakpointSpec) error {
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}
	bps := make([]map[string]any, 0, len(specs))
	for _, s := range specs {
		m := map[string]any{"line": s.Line}
		if s.Condition != "" {
			m["condition"] = s.Condition
		}
		bps = append(bps, m)
	}
	_, err := c.request(ctx, "setBreakpoints", map[string]any{
		"source":      map[string]any{"path": absPath},
		"breakpoints": bps,
	})
	return err
}

func (c *Client) Continue(ctx context.Context) error {
	return c.resume(ctx, "continue", map[string]any{"threadId": c.activeThreadID()})
}

func (c *Client) StepOver(ctx context.Context) error {
	return c.resume(ctx, "next", map[string]any{"threadId": c.activeThreadID()})
}

// StepInTarget represents one callable target on the paused line (DAP stepInTargets).
type StepInTarget struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

func (c *Client) StepIn(ctx context.Context) error {
	return c.resume(ctx, "stepIn", map[string]any{"threadId": c.activeThreadID()})
}

// StepInTargets queries DAP stepInTargets for the given stack frame (GoLand ⇧F7 Smart Step Into).
func (c *Client) StepInTargets(ctx context.Context, frameID int) ([]StepInTarget, error) {
	if frameID <= 0 {
		c.stateMu.RLock()
		if len(c.snap.Stack) > 0 {
			frameID = c.snap.Stack[0].ID
		}
		c.stateMu.RUnlock()
	}
	if frameID <= 0 {
		return nil, nil
	}
	raw, err := c.request(ctx, "stepInTargets", map[string]any{"frameId": frameID})
	if err != nil {
		return nil, err
	}
	var body struct {
		Targets []StepInTarget `json:"targets"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return body.Targets, nil
}

// StepInTarget executes stepIn directly into targetID returned by StepInTargets.
func (c *Client) StepInTarget(ctx context.Context, targetID int) error {
	tid := c.activeThreadID()
	args := map[string]any{"threadId": tid}
	if targetID > 0 {
		args["targetId"] = targetID
	}
	return c.resume(ctx, "stepIn", args)
}

func (c *Client) StepOut(ctx context.Context) error {
	return c.resume(ctx, "stepOut", map[string]any{"threadId": c.activeThreadID()})
}

func (c *Client) Pause(ctx context.Context) error {
	_, err := c.request(ctx, "pause", map[string]any{"threadId": c.activeThreadID()})
	return err
}

// Evaluate evaluates a Go expression in the top paused stack frame (or frameID if > 0).
func (c *Client) Evaluate(ctx context.Context, expr string, frameID int) (string, string, error) {
	return c.evaluateWithContext(ctx, expr, frameID, "repl")
}

// EvaluateClipboard evaluates an expression using the DAP "clipboard" context so
// Delve returns the full untruncated string/value rather than its short preview.
func (c *Client) EvaluateClipboard(ctx context.Context, expr string, frameID int) (string, string, error) {
	return c.evaluateWithContext(ctx, expr, frameID, "clipboard")
}

func (c *Client) evaluateWithContext(ctx context.Context, expr string, frameID int, evalCtx string) (string, string, error) {
	if frameID <= 0 {
		c.stateMu.RLock()
		if len(c.snap.Stack) > 0 {
			frameID = c.snap.Stack[0].ID
		}
		c.stateMu.RUnlock()
	}
	args := map[string]any{
		"expression": expr,
		"context":    evalCtx,
	}
	if frameID > 0 {
		args["frameId"] = frameID
	}
	raw, err := c.request(ctx, "evaluate", args)
	if err != nil {
		return "", "", err
	}
	var res struct {
		Result string `json:"result"`
		Type   string `json:"type"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", "", err
	}
	return res.Result, res.Type, nil
}

// SelectFrame switches the inspected stack frame and reloads its local variables.
func (c *Client) SelectFrame(ctx context.Context, frameID int) error {
	vars, err := c.fetchFrameVariables(ctx, frameID)
	if err != nil {
		return err
	}
	c.stateMu.Lock()
	c.snap.Variables = vars
	for _, f := range c.snap.Stack {
		if f.ID == frameID && f.Path != "" {
			c.snap.CurrentPath = f.Path
			c.snap.CurrentRelPath = f.RelPath
			c.snap.CurrentLine = f.Line
			break
		}
	}
	c.stateMu.Unlock()
	c.emitChange()
	return nil
}

// SelectThread switches the inspected goroutine/thread, reloads its stackTrace
// and top frame variables, and updates the live snapshot.
func (c *Client) SelectThread(ctx context.Context, threadID int) error {
	if threadID <= 0 {
		return errors.New("invalid thread id")
	}
	stack := c.fetchStackTrace(ctx, threadID)
	var vars []Variable
	var curPath, curRel string
	var curLine int
	if len(stack) > 0 {
		curPath = stack[0].Path
		curRel = stack[0].RelPath
		curLine = stack[0].Line
		vars, _ = c.fetchFrameVariables(ctx, stack[0].ID)
	}
	c.stateMu.Lock()
	c.snap.StoppedThreadID = threadID
	c.snap.Stack = stack
	c.snap.Variables = vars
	if curPath != "" {
		c.snap.CurrentPath = curPath
		c.snap.CurrentRelPath = curRel
		c.snap.CurrentLine = curLine
	}
	c.stateMu.Unlock()
	c.emitChange()
	return nil
}

// ExpandVariable fetches child fields/elements for a compound variable reference (struct/map/slice).
func (c *Client) ExpandVariable(ctx context.Context, varRef int) ([]Variable, error) {
	if varRef <= 0 {
		return nil, nil
	}
	raw, err := c.request(ctx, "variables", map[string]any{
		"variablesReference": varRef,
	})
	if err != nil {
		return nil, err
	}
	var vb struct {
		Variables []struct {
			Name               string `json:"name"`
			Value              string `json:"value"`
			Type               string `json:"type"`
			EvaluateName       string `json:"evaluateName"`
			VariablesReference int    `json:"variablesReference"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(raw, &vb); err != nil {
		return nil, err
	}
	out := make([]Variable, 0, len(vb.Variables))
	for _, v := range vb.Variables {
		out = append(out, Variable{
			Name:         v.Name,
			Value:        v.Value,
			Type:         v.Type,
			EvaluateName: v.EvaluateName,
			Ref:          v.VariablesReference,
		})
	}
	return out, nil
}

// Close ends the debug session gracefully by sending a DAP disconnect request (which
// terminates a launched debuggee but only detaches from an attached process) before
// marking the client closed and reaping the dlv subprocess.
func (c *Client) Close() error {
	if !c.closing.CompareAndSwap(false, true) {
		return nil
	}
	// Invalidate any paused-state refresh still in flight so it cannot land after
	// the session ended (refreshPausedState also checks closing for later ones).
	c.stateMu.Lock()
	c.resumeSeq++
	c.stateMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	_, _ = c.request(ctx, "disconnect", map[string]any{"terminateDebuggee": !c.attached})
	cancel()

	c.closed.Store(true)
	if c.conn != nil {
		_ = c.conn.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		waitCh := make(chan error, 1)
		go func() {
			waitCh <- c.cmd.Wait()
		}()
		select {
		case <-waitCh:
			// dlv is gone, but children it started (e.g. a `go build` cancelled
			// mid-compile) may still be running in its process group.
			killProcessGroup(c.cmd)
		case <-time.After(500 * time.Millisecond):
			killProcessGroup(c.cmd)
			select {
			case <-waitCh:
			case <-time.After(1 * time.Second):
			}
		}
	}
	if c.tempDir != "" {
		_ = os.RemoveAll(c.tempDir)
	}
	c.stateMu.Lock()
	c.snap.State = "exited"
	c.snap.CurrentPath = ""
	c.snap.CurrentRelPath = ""
	c.snap.CurrentLine = 0
	c.stateMu.Unlock()
	c.emitChange()
	return nil
}

func (c *Client) activeThreadID() int {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	if c.snap.StoppedThreadID > 0 {
		return c.snap.StoppedThreadID
	}
	return 1
}

// resume sends an execution request (continue/next/stepIn/stepOut) and marks the session
// running, unless the debuggee already stopped again while the request was in flight —
// otherwise a fast step's fresh paused state would be clobbered back to "running".
func (c *Client) resume(ctx context.Context, command string, args map[string]any) error {
	c.stateMu.Lock()
	seq := c.stopSeq
	c.resumeSeq++
	c.stateMu.Unlock()
	if _, err := c.request(ctx, command, args); err != nil {
		return err
	}
	c.stateMu.Lock()
	if c.stopSeq != seq {
		c.stateMu.Unlock()
		return nil
	}
	c.setRunningLocked()
	c.stateMu.Unlock()
	c.emitChange()
	return nil
}

// WaitUntilStopped blocks until the debuggee is no longer starting or running (paused at
// a new location or exited), the session closes, or ctx is done, and returns the latest snapshot.
func (c *Client) WaitUntilStopped(ctx context.Context) Snapshot {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		snap := c.Snapshot()
		if snap.State != "running" && snap.State != "starting" && snap.State != "" {
			return snap
		}
		select {
		case <-ctx.Done():
			return c.Snapshot()
		case <-c.done:
			return c.Snapshot()
		case <-ticker.C:
		}
	}
}

func (c *Client) markRunning() {
	c.stateMu.Lock()
	c.setRunningLocked()
	c.stateMu.Unlock()
	c.emitChange()
}

func (c *Client) setRunningLocked() {
	c.snap.State = "running"
	c.snap.CurrentPath = ""
	c.snap.CurrentRelPath = ""
	c.snap.CurrentLine = 0
}

func (c *Client) emitChange() {
	if c.onChange != nil {
		c.onChange(c.Snapshot())
	}
}

func (c *Client) request(ctx context.Context, command string, args any) (json.RawMessage, error) {
	if c.closed.Load() {
		return nil, errors.New("debug session closed")
	}
	seq := int(c.nextSeq.Add(1))
	var rawArgs json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		rawArgs = b
	}
	ch := make(chan pendingResp, 1)
	c.pendingMu.Lock()
	c.pending[seq] = ch
	c.pendingMu.Unlock()

	msg := dapMessage{
		Seq:       seq,
		Type:      "request",
		Command:   command,
		Arguments: rawArgs,
	}
	if err := c.writeMessage(msg); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, seq)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case r := <-ch:
		return r.body, r.err
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, seq)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("dlv dap connection closed")
	}
}

func (c *Client) writeMessage(msg dapMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := io.WriteString(c.conn, header); err != nil {
		return err
	}
	_, err = c.conn.Write(body)
	return err
}

func (c *Client) readLoop() {
	defer func() {
		c.pendingMu.Lock()
		for seq, ch := range c.pending {
			ch <- pendingResp{err: errors.New("dlv dap closed")}
			delete(c.pending, seq)
		}
		c.pendingMu.Unlock()
		c.stateMu.Lock()
		if c.snap.State != "exited" {
			c.stopSeq++
			c.snap.State = "exited"
			c.snap.CurrentPath = ""
			c.snap.CurrentRelPath = ""
			c.snap.CurrentLine = 0
		}
		c.stateMu.Unlock()
		// Close done only after "exited" is recorded so WaitUntilStopped never sees a
		// finished session as still running.
		close(c.done)
		c.emitChange()
	}()

	for {
		contentLen := -1
		for {
			line, err := c.reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				n, err := strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
				if err == nil {
					contentLen = n
				}
			}
		}
		if contentLen <= 0 {
			continue
		}
		buf := make([]byte, contentLen)
		if _, err := io.ReadFull(c.reader, buf); err != nil {
			return
		}
		var msg dapMessage
		if err := json.Unmarshal(buf, &msg); err != nil {
			continue
		}

		switch msg.Type {
		case "response":
			c.pendingMu.Lock()
			ch, ok := c.pending[msg.RequestSeq]
			if ok {
				delete(c.pending, msg.RequestSeq)
			}
			c.pendingMu.Unlock()
			if ok {
				var err error
				if !msg.Success {
					errMsg := msg.Message
					var errBody struct {
						Error struct {
							Format string `json:"format"`
						} `json:"error"`
					}
					if json.Unmarshal(msg.Body, &errBody) == nil && errBody.Error.Format != "" {
						errMsg = errBody.Error.Format
					}
					err = errors.New(errMsg)
				}
				ch <- pendingResp{body: msg.Body, err: err}
			}
		case "event":
			c.handleEvent(msg)
		}
	}
}

func (c *Client) handleEvent(msg dapMessage) {
	switch msg.Event {
	case "initialized":
		c.initOnce.Do(func() { close(c.initializedCh) })
	case "output":
		var body struct {
			Category string `json:"category"`
			Output   string `json:"output"`
		}
		if json.Unmarshal(msg.Body, &body) == nil && body.Output != "" {
			c.stateMu.Lock()
			lines := strings.Split(strings.TrimRight(body.Output, "\n"), "\n")
			for i := range lines {
				lines[i] = strings.TrimRight(lines[i], "\r")
			}
			c.snap.Output = append(c.snap.Output, lines...)
			c.snap.Output = trimOutputLinesLocked(c.snap.Output)
			c.snap.OutputSeq++
			c.stateMu.Unlock()
			c.emitChange()
		}
	case "stopped":
		var body struct {
			Reason   string `json:"reason"`
			ThreadID int    `json:"threadId"`
		}
		if json.Unmarshal(msg.Body, &body) == nil {
			go c.refreshPausedState(body.ThreadID, body.Reason)
		}
	case "continued":
		c.markRunning()
	case "terminated", "exited":
		c.stateMu.Lock()
		c.stopSeq++
		c.snap.State = "exited"
		c.snap.CurrentPath = ""
		c.snap.CurrentRelPath = ""
		c.snap.CurrentLine = 0
		c.stateMu.Unlock()
		c.emitChange()
	}
}

func (c *Client) refreshPausedState(threadID int, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.stateMu.RLock()
	gen := c.resumeSeq
	c.stateMu.RUnlock()

	goroutines := c.fetchThreads(ctx)
	if threadID <= 0 && len(goroutines) > 0 {
		threadID = goroutines[0].ID
	}
	stack := c.fetchStackTrace(ctx, threadID)
	var vars []Variable
	var curPath, curRel string
	var curLine int
	if len(stack) > 0 {
		curPath = stack[0].Path
		curRel = stack[0].RelPath
		curLine = stack[0].Line
		vars, _ = c.fetchFrameVariables(ctx, stack[0].ID)
	}

	c.stateMu.Lock()
	if c.resumeSeq != gen || c.closing.Load() || c.snap.State == "exited" {
		// Execution resumed, or the session ended, while this refresh was in
		// flight; its data is stale and must not resurrect a "paused" state.
		c.stateMu.Unlock()
		return
	}
	c.stopSeq++
	c.snap.State = "paused"
	c.snap.StopReason = reason
	c.snap.StoppedThreadID = threadID
	c.snap.CurrentPath = curPath
	c.snap.CurrentRelPath = curRel
	c.snap.CurrentLine = curLine
	c.snap.Goroutines = goroutines
	c.snap.Stack = stack
	c.snap.Variables = vars
	c.stateMu.Unlock()
	c.emitChange()
}

func (c *Client) fetchThreads(ctx context.Context) []Goroutine {
	raw, err := c.request(ctx, "threads", nil)
	if err != nil {
		return nil
	}
	var body struct {
		Threads []Goroutine `json:"threads"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return nil
	}
	return body.Threads
}

func (c *Client) fetchStackTrace(ctx context.Context, threadID int) []StackFrame {
	raw, err := c.request(ctx, "stackTrace", map[string]any{
		"threadId":   threadID,
		"startFrame": 0,
		"levels":     30,
	})
	if err != nil {
		return nil
	}
	var body struct {
		StackFrames []struct {
			ID     int    `json:"id"`
			Name   string `json:"name"`
			Line   int    `json:"line"`
			Column int    `json:"column"`
			Source struct {
				Path string `json:"path"`
			} `json:"source"`
		} `json:"stackFrames"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return nil
	}
	out := make([]StackFrame, 0, len(body.StackFrames))
	for _, f := range body.StackFrames {
		p := filepath.Clean(f.Source.Path)
		rel := p
		if f.Source.Path != "" {
			if r, err := filepath.Rel(c.rootDir, p); err == nil {
				rel = filepath.ToSlash(r)
			}
		} else {
			p = ""
			rel = ""
		}
		out = append(out, StackFrame{
			ID:      f.ID,
			Name:    f.Name,
			Path:    p,
			RelPath: rel,
			Line:    f.Line,
			Col:     f.Column,
		})
	}
	return out
}

func (c *Client) fetchFrameVariables(ctx context.Context, frameID int) ([]Variable, error) {
	raw, err := c.request(ctx, "scopes", map[string]any{"frameId": frameID})
	if err != nil {
		return nil, err
	}
	var scopesBody struct {
		Scopes []struct {
			Name               string `json:"name"`
			VariablesReference int    `json:"variablesReference"`
		} `json:"scopes"`
	}
	if err := json.Unmarshal(raw, &scopesBody); err != nil {
		return nil, err
	}

	var all []Variable
	for _, sc := range scopesBody.Scopes {
		if sc.VariablesReference == 0 {
			continue
		}
		// Skip huge Globals scope unless there are no Locals; keep Locals & Arguments crisp.
		if strings.EqualFold(sc.Name, "Globals") {
			continue
		}
		vraw, err := c.request(ctx, "variables", map[string]any{
			"variablesReference": sc.VariablesReference,
		})
		if err != nil {
			continue
		}
		var vb struct {
			Variables []struct {
				Name               string `json:"name"`
				Value              string `json:"value"`
				Type               string `json:"type"`
				EvaluateName       string `json:"evaluateName"`
				VariablesReference int    `json:"variablesReference"`
			} `json:"variables"`
		}
		if json.Unmarshal(vraw, &vb) != nil {
			continue
		}
		for _, v := range vb.Variables {
			all = append(all, Variable{
				Name:         v.Name,
				Value:        v.Value,
				Type:         v.Type,
				EvaluateName: v.EvaluateName,
				Ref:          v.VariablesReference,
			})
		}
	}
	return all, nil
}
