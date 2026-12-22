package ui

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gode/internal/config"
)

func TestBuildTerminalLaunchCommandDirectArgv(t *testing.T) {
	t.Parallel()
	origArgv := []string{"/opt/homebrew/bin/claude", "mcp", "auth", "my server; $(id) `uname` 'quoted'"}
	opts := terminalLaunch{
		shellPath: "/bin/zsh",
		script:    "echo should-not-run",
		argv:      origArgv,
	}

	resolved, cmd := buildTerminalLaunchCommand(opts, "/bin/sh")
	if resolved != origArgv[0] {
		t.Fatalf("expected resolvedShell=%q, got %q", origArgv[0], resolved)
	}
	if !reflect.DeepEqual(cmd, origArgv) {
		t.Fatalf("expected direct argv %v, got %v", origArgv, cmd)
	}

	// Mutating the caller's slice must not alter the constructed command.
	origArgv[1] = "mutated"
	if cmd[1] != "mcp" {
		t.Fatalf("expected defensive copy of argv, got mutated cmd=%v", cmd)
	}
}

func TestBuildTerminalLaunchCommandScriptAndInteractive(t *testing.T) {
	t.Parallel()
	resolved, cmd := buildTerminalLaunchCommand(terminalLaunch{
		shellPath: "bash",
		script:    "echo hello && pwd",
	}, "/bin/zsh")
	if resolved != "bash" {
		t.Fatalf("expected resolvedShell=bash, got %q", resolved)
	}
	wantScript := []string{"bash", "-c", "echo hello && pwd"}
	if !reflect.DeepEqual(cmd, wantScript) {
		t.Fatalf("expected scripted cmd %v, got %v", wantScript, cmd)
	}

	// Interactive fallback uses defaultShell when shellPath is empty.
	if runtime.GOOS != "windows" {
		resolvedShell, interactiveCmd := buildTerminalLaunchCommand(terminalLaunch{}, "/bin/sh")
		if resolvedShell != "/bin/sh" {
			t.Fatalf("expected default shell /bin/sh, got %q", resolvedShell)
		}
		if len(interactiveCmd) == 0 || interactiveCmd[0] != "/bin/sh" {
			t.Fatalf("expected interactive command starting with /bin/sh, got %v", interactiveCmd)
		}
	}
}

func TestBuildTerminalLaunchEnvSkipAutoVenv(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var actPath string
	if runtime.GOOS == "windows" {
		actPath = filepath.Join(root, ".venv", "Scripts", "activate")
	} else {
		actPath = filepath.Join(root, ".venv", "bin", "activate")
	}
	if err := os.MkdirAll(filepath.Dir(actPath), 0o755); err != nil {
		t.Fatalf("mkdir venv: %v", err)
	}
	if err := os.WriteFile(actPath, []byte("# venv"), 0o644); err != nil {
		t.Fatalf("write activate: %v", err)
	}

	cfg := config.Settings{
		TerminalShellIntegration: true,
		TerminalPrompt:           "custom$ ",
	}

	// Baseline: auto-venv + PS1 + shell integration are active when skipAutoVenv is false.
	baseEnv, baseVenv, baseInteg := buildTerminalLaunchEnv(terminalLaunch{}, cfg, root, root)
	if baseVenv != ".venv" {
		t.Fatalf("expected baseline venvName=.venv, got %q", baseVenv)
	}
	if !baseInteg {
		t.Fatalf("expected baseline shellIntegration=true")
	}
	hasPrefix := func(env []string, prefix string) bool {
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				return true
			}
		}
		return false
	}
	if !hasPrefix(baseEnv, "VIRTUAL_ENV=") || !hasPrefix(baseEnv, "PATH=") || !hasPrefix(baseEnv, "PS1=") {
		t.Fatalf("expected VIRTUAL_ENV, PATH, PS1 in baseline env, got %v", baseEnv)
	}

	// With skipAutoVenv: no venv, no PS1, no shell integration — only explicit extraEnv passes through.
	mcpEnv, mcpVenv, mcpInteg := buildTerminalLaunchEnv(terminalLaunch{
		argv:         []string{"claude", "mcp", "auth", "linear"},
		forceVenv:    true,
		skipAutoVenv: true,
		extraEnv:     []string{"NO_COLOR=1", "   ", "MCP_TEST=ok"},
	}, cfg, root, root)
	if mcpVenv != "" {
		t.Fatalf("expected empty venvName with skipAutoVenv, got %q", mcpVenv)
	}
	if mcpInteg {
		t.Fatalf("expected shellIntegration=false with skipAutoVenv")
	}
	if hasPrefix(mcpEnv, "VIRTUAL_ENV=") || hasPrefix(mcpEnv, "PATH=") || hasPrefix(mcpEnv, "PS1=") {
		t.Fatalf("expected no venv/PS1 env injection with skipAutoVenv, got %v", mcpEnv)
	}
	wantEnv := []string{"NO_COLOR=1", "MCP_TEST=ok"}
	if !reflect.DeepEqual(mcpEnv, wantEnv) {
		t.Fatalf("expected extraEnv %v, got %v", wantEnv, mcpEnv)
	}

	// Direct argv alone also disables shell integration even if skipAutoVenv is false.
	_, _, argvInteg := buildTerminalLaunchEnv(terminalLaunch{
		argv: []string{"codex", "mcp", "login", "linear"},
	}, cfg, root, root)
	if argvInteg {
		t.Fatalf("expected shellIntegration=false when argv is set")
	}
}

func TestTermSessionFireExitOnceConcurrentRace(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var gotCode atomic.Int32
	gotCode.Store(999)

	sess := &termSession{
		id:   1,
		opID: 42,
		onExit: func(code int) {
			calls.Add(1)
			gotCode.Store(int32(code))
		},
	}

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		code := 0
		if i%2 == 1 {
			code = -1
		}
		go func(c int) {
			defer wg.Done()
			<-start
			sess.fireExitOnce(c)
		}(code)
	}
	close(start)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected onExit to run exactly once, got %d", calls.Load())
	}
	if !sess.exited.Load() {
		t.Fatalf("expected sess.exited to be true")
	}
	if got := gotCode.Load(); got != sess.exitCode.Load() || (got != 0 && got != -1) {
		t.Fatalf("expected consistent recorded/delivered exit code (0 or -1), got delivered=%d recorded=%d", got, sess.exitCode.Load())
	}
}

func TestCloseTerminalSessionFiresExitOnceForRunningOpOnly(t *testing.T) {
	t.Parallel()
	t.Run("manual close while running fires -1 once", func(t *testing.T) {
		var codes []int
		sess := &termSession{
			id:     1,
			name:   "MCP Auth",
			opID:   101,
			onExit: func(code int) { codes = append(codes, code) },
		}
		app := &App{
			termSessions: []*termSession{sess},
			activeTermID: 1,
		}

		app.closeTerminalSession(1)
		if len(app.termSessions) != 0 {
			t.Fatalf("expected session removed, got %d", len(app.termSessions))
		}
		if !sess.exited.Load() || sess.exitCode.Load() != -1 {
			t.Fatalf("expected exited=true exitCode=-1, got exited=%v code=%d", sess.exited.Load(), sess.exitCode.Load())
		}
		// Late PTY OnExit race must not overwrite exitCode or invoke onExit again.
		sess.recordExit(143)
		sess.fireExitOnce(143)
		if sess.exitCode.Load() != -1 {
			t.Fatalf("expected exitCode to stay -1, got %d", sess.exitCode.Load())
		}
		if !reflect.DeepEqual(codes, []int{-1}) {
			t.Fatalf("expected single onExit(-1), got %v", codes)
		}
	})

	t.Run("closing already exited op terminal does not overwrite exit code or refire", func(t *testing.T) {
		var codes []int
		sess := &termSession{
			id:     2,
			name:   "MCP Auth",
			opID:   102,
			onExit: func(code int) { codes = append(codes, code) },
		}
		app := &App{
			termSessions: []*termSession{sess},
			activeTermID: 2,
		}

		// Simulate normal process exit with code 0 before the user closes the tab.
		sess.recordExit(0)
		sess.fireExitOnce(0)
		app.closeTerminalSession(2)

		if sess.exitCode.Load() != 0 {
			t.Fatalf("expected exitCode to stay 0, got %d", sess.exitCode.Load())
		}
		if !reflect.DeepEqual(codes, []int{0}) {
			t.Fatalf("expected single onExit(0), got %v", codes)
		}
	})

	t.Run("closeOtherTerminals and closeAllTerminals unblock running op waiters", func(t *testing.T) {
		var gotOther, gotAll []int
		keep := &termSession{id: 1, name: "zsh"}
		opA := &termSession{id: 2, name: "Auth A", opID: 201, onExit: func(c int) { gotOther = append(gotOther, c) }}
		opB := &termSession{id: 3, name: "Auth B", opID: 202, onExit: func(c int) { gotAll = append(gotAll, c) }}

		app := &App{
			termSessions: []*termSession{keep, opA},
			activeTermID: 1,
		}
		app.closeOtherTerminals(1)
		if !reflect.DeepEqual(gotOther, []int{-1}) || !opA.exited.Load() {
			t.Fatalf("expected closeOtherTerminals to fire -1 for opA, got %v exited=%v", gotOther, opA.exited.Load())
		}

		app.termSessions = append(app.termSessions, opB)
		app.closeAllTerminals()
		if !reflect.DeepEqual(gotAll, []int{-1}) || !opB.exited.Load() {
			t.Fatalf("expected closeAllTerminals to fire -1 for opB, got %v exited=%v", gotAll, opB.exited.Load())
		}
	})
}

func TestCancelAndHasRunningMCPAuthTerminal(t *testing.T) {
	t.Parallel()
	var exitedCalls, running10Calls, running11Calls int

	regular := &termSession{id: 1, name: "zsh", opID: 0}
	alreadyExited := &termSession{
		id:             2,
		name:           "Auth 9",
		opID:           9,
		keepOpenOnExit: true,
		onExit:         func(int) { exitedCalls++ },
	}
	alreadyExited.recordExit(0)

	running10 := &termSession{
		id:             3,
		name:           "Auth 10",
		opID:           10,
		keepOpenOnExit: true,
		onExit:         func(int) { running10Calls++ },
	}
	running11 := &termSession{
		id:             4,
		name:           "Auth 11",
		opID:           11,
		keepOpenOnExit: true,
		onExit:         func(int) { running11Calls++ },
	}

	app := &App{
		termSessions: []*termSession{regular, alreadyExited, running10, running11},
		activeTermID: 4,
	}

	// opID 0 is never treated as an MCP auth terminal.
	if app.hasRunningMCPAuthTerminal(0) {
		t.Fatalf("expected hasRunningMCPAuthTerminal(0) == false")
	}
	if app.cancelMCPAuthTerminal(0) {
		t.Fatalf("expected cancelMCPAuthTerminal(0) == false")
	}
	if len(app.termSessions) != 4 {
		t.Fatalf("expected cancel(0) not to mutate termSessions, got %d", len(app.termSessions))
	}

	// Already-exited opID 9: not running, cancel returns false without closing or touching other ops.
	if app.hasRunningMCPAuthTerminal(9) {
		t.Fatalf("expected hasRunningMCPAuthTerminal(9) == false for exited terminal")
	}
	if app.cancelMCPAuthTerminal(9) {
		t.Fatalf("expected cancelMCPAuthTerminal(9) == false for already-exited terminal")
	}
	if len(app.termSessions) != 4 || app.activeTermID != 4 {
		t.Fatalf("expected cancel of exited op not to mutate state, got len=%d active=%d", len(app.termSessions), app.activeTermID)
	}
	if exitedCalls != 0 {
		t.Fatalf("expected no callback fired for already-exited op 9, got %d", exitedCalls)
	}

	// Running opIDs 10 and 11 are reported accurately.
	if !app.hasRunningMCPAuthTerminal(10) || !app.hasRunningMCPAuthTerminal(11) {
		t.Fatalf("expected ops 10 and 11 to be running")
	}

	// Cancelling opID 10 must close ONLY opID 10 and leave opID 11 (and opID 9 / regular) intact.
	if !app.cancelMCPAuthTerminal(10) {
		t.Fatalf("expected cancelMCPAuthTerminal(10) == true")
	}
	if app.hasRunningMCPAuthTerminal(10) {
		t.Fatalf("expected op 10 to no longer be running after cancel")
	}
	if !running10.exited.Load() || running10.exitCode.Load() != -1 || running10Calls != 1 {
		t.Fatalf("expected op 10 exited=-1 with 1 callback, got exited=%v code=%d calls=%d",
			running10.exited.Load(), running10.exitCode.Load(), running10Calls)
	}
	if !app.hasRunningMCPAuthTerminal(11) || running11.exited.Load() || running11Calls != 0 {
		t.Fatalf("expected newer op 11 to remain running untouched")
	}
	if len(app.termSessions) != 3 || app.findTermSession(2) == nil || app.findTermSession(4) == nil {
		t.Fatalf("expected only op 10 removed, remaining=%d", len(app.termSessions))
	}

	// Second cancel on opID 10 is a no-op and still does not touch opID 11.
	if app.cancelMCPAuthTerminal(10) {
		t.Fatalf("expected second cancelMCPAuthTerminal(10) == false")
	}
	if !app.hasRunningMCPAuthTerminal(11) {
		t.Fatalf("expected op 11 still running after duplicate cancel of op 10")
	}
}

func TestSpawnMCPAuthTerminalValidationAndImmediateFailure(t *testing.T) {
	t.Parallel()
	t.Run("rejects empty argv without opening panel", func(t *testing.T) {
		app := &App{showBottom: false, bottomTab: bottomProblems}
		if got := app.spawnMCPAuthTerminal("OAuth", "", nil, nil, 7, nil); got != nil {
			t.Fatalf("expected nil session for empty argv, got %+v", got)
		}
		if got := app.spawnMCPAuthTerminal("OAuth", "", []string{"   "}, nil, 7, nil); got != nil {
			t.Fatalf("expected nil session for blank argv[0], got %+v", got)
		}
		if app.showBottom || app.bottomTab != bottomProblems || len(app.termSessions) != 0 {
			t.Fatalf("expected UI state unchanged on invalid argv, got showBottom=%v tab=%d terms=%d",
				app.showBottom, app.bottomTab, len(app.termSessions))
		}
	})

	t.Run("immediate spawn failure fires onExit(-1) headless", func(t *testing.T) {
		dir := t.TempDir()
		missingBin := filepath.Join(dir, "definitely-missing-mcp-cli")
		app := &App{
			showBottom: false,
			showGitLog: true,
			bottomTab:  bottomProblems,
			cfg: config.Settings{
				TerminalShellIntegration: true,
				TerminalPrompt:           "bad$ ",
			},
		}

		var gotCodes []int
		sess := app.spawnMCPAuthTerminal("OAuth · linear", dir, []string{missingBin, "mcp", "auth", "linear"}, []string{"NO_COLOR=1"}, 55, func(code int) {
			gotCodes = append(gotCodes, code)
		})
		if sess == nil {
			t.Fatalf("expected non-nil termSession even on terminal.New failure")
		}
		if !app.showBottom || app.bottomTab != bottomTerminal {
			t.Fatalf("expected bottom terminal panel open, got showBottom=%v bottomTab=%d", app.showBottom, app.bottomTab)
		}
		if app.showGitLog {
			t.Fatalf("expected bottom git log collapsed when opening terminal dock")
		}
		if sess.opID != 55 || !sess.keepOpenOnExit || sess.shellPath != missingBin || sess.venvName != "" {
			t.Fatalf("unexpected session metadata: opID=%d keepOpen=%v shell=%q venv=%q",
				sess.opID, sess.keepOpenOnExit, sess.shellPath, sess.venvName)
		}
		if sess.err == "" {
			t.Fatalf("expected terminal.New failure to populate sess.err")
		}
		if !sess.exited.Load() || sess.exitCode.Load() != -1 {
			t.Fatalf("expected exited=true exitCode=-1 on spawn failure, got exited=%v code=%d",
				sess.exited.Load(), sess.exitCode.Load())
		}
		if app.hasRunningMCPAuthTerminal(55) {
			t.Fatalf("expected failed spawn not to report running")
		}
		if !reflect.DeepEqual(gotCodes, []int{-1}) {
			t.Fatalf("expected deterministic onExit(-1) callback, got %v", gotCodes)
		}
		if !app.showTerminalSessionStrip(sess, false) {
			t.Fatalf("expected session strip shown for keepOpenOnExit terminal")
		}
	})

	t.Run("immediate spawn failure uses postUI when dispatcher is present", func(t *testing.T) {
		dir := t.TempDir()
		missingBin := filepath.Join(dir, "definitely-missing-mcp-cli")
		var queued []func()
		app := &App{
			testPostUIHook: func(fn func()) {
				queued = append(queued, fn)
			},
		}

		var gotCodes []int
		sess := app.spawnMCPAuthTerminal("OAuth · linear", dir, []string{missingBin, "mcp", "auth", "linear"}, nil, 56, func(code int) {
			gotCodes = append(gotCodes, code)
		})
		if sess == nil || !sess.exited.Load() || sess.exitCode.Load() != -1 {
			t.Fatalf("expected failed session already marked exited before postUI flush")
		}
		if len(gotCodes) != 0 {
			t.Fatalf("expected onExit deferred to postUI, already got %v", gotCodes)
		}
		if len(queued) != 1 {
			t.Fatalf("expected 1 queued postUI callback, got %d", len(queued))
		}
		queued[0]()
		if !reflect.DeepEqual(gotCodes, []int{-1}) {
			t.Fatalf("expected onExit(-1) after postUI flush, got %v", gotCodes)
		}
	})
}
