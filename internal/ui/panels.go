package ui

import (
	"context"
	"errors"
	"fmt"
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
	"weak"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/gotools"
	"gode/internal/keymap"
	"gode/internal/theme"
)

const (
	bottomGitLog    = 0
	bottomTerminal  = 1
	bottomDebug     = 2
	bottomProblems  = 3
	bottomTests     = 4
	bottomProfiler  = 5
	bottomMCP       = 6
	bottomUsages    = 7
	bottomLogs      = 8
	bottomHierarchy = 9
	bottomPlugin    = 10
	bottomDeveloper = 11
)

type evalHistoryItem struct {
	Expr   string
	Output string
	IsErr  bool
}

type termSession struct {
	id                 int
	name               string
	liveTitle          atomic.Value // string, published by the PTY reader
	shellPath          string
	scripted           bool
	keepOpenOnExit     bool
	venvName           string
	term               *terminal.Terminal
	err                string
	opID               uint64
	exited             atomic.Bool
	exitCode           atomic.Int32
	recordExitOnce     sync.Once
	exitOnce           sync.Once
	onExit             func(int)
	appliedTheme       theme.ID
	appliedDark        bool
	appliedFont        string
	appliedSize        float32
	appliedWeight      int
	appliedThicken     bool
	appliedCursorStyle string
	appliedCursorBlink bool
	lastSearchQuery    string
	searchTarget       bool
	viewHandle         ui.Handle
	searchHandle       ui.Handle
}

type shellProfile struct {
	Name string
	Path string
}

type terminalLaunch struct {
	shellPath      string
	script         string // Nonempty runs a single script and keeps its output visible on exit.
	forceVenv      bool
	argv           []string           // Direct executable + arguments passed without shell -c interpolation.
	extraEnv       []string           // Explicit additional KEY=VALUE environment entries.
	skipAutoVenv   bool               // Skip project venv detection, PS1 injection, and shell integration.
	keepOpenOnExit bool               // Keep the terminal tab open after exit so users can inspect output.
	opID           uint64             // MCP operation binding ID (0 for regular terminals).
	onExit         func(exitCode int) // Optional UI-thread exit callback invoked at most once.
}

type detectedRunConfigsCacheEntry struct {
	configs   []config.RunConfig
	checkedAt time.Time
}

var (
	detectedRunConfigsMu    sync.Mutex
	detectedRunConfigsCache = map[string]detectedRunConfigsCacheEntry{}
)

func terminalFontWeight(weight string) int {
	switch strings.ToLower(strings.TrimSpace(weight)) {
	case "medium":
		return 500
	case "semibold":
		return 600
	case "bold":
		return 700
	default:
		return 400
	}
}

func terminalCursorStyle(style string) terminal.CursorStyle {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "block":
		return terminal.CursorBlock
	case "underline":
		return terminal.CursorUnderline
	default:
		return terminal.CursorBar
	}
}

func terminalCursorDECSCUSR(style string, blink bool) string {
	var code int
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "block":
		if blink {
			code = 1
		} else {
			code = 2
		}
	case "underline":
		if blink {
			code = 3
		} else {
			code = 4
		}
	default: // "bar"
		if blink {
			code = 5
		} else {
			code = 6
		}
	}
	return fmt.Sprintf("\x1b[%d q", code)
}

func (a *App) terminalFontSpec(p theme.Palette) terminal.Font {
	size := a.cfg.FontSize
	if size < 10 || size > 24 {
		size = 13
	}
	fam := strings.TrimSpace(a.cfg.FontFamily)
	if fam == "" {
		fam = "JetBrains Mono, Menlo, monospace"
	} else if !strings.Contains(strings.ToLower(fam), "monospace") {
		fam += ", Menlo, monospace"
	}
	return terminal.Font{
		Family:     fam,
		Size:       size,
		Weight:     terminalFontWeight(a.cfg.TerminalFontWeight),
		LineHeight: 1.24,
		Thicken:    a.cfg.FontThicken,
	}
}

func (a *App) terminalSpawnPalette() theme.Palette {
	sysDark := true
	if strings.EqualFold(strings.TrimSpace(a.cfg.ThemeMode), "light") {
		sysDark = false
	}
	if a.cfg.Theme != "" && a.cfg.Theme != a.lastSyncedTheme {
		return theme.Resolve(a.cfg.Theme, sysDark)
	}
	return theme.Resolve(theme.ID(a.cfg.EffectiveTheme(sysDark)), sysDark)
}

func (a *App) syncTerminalAppearance(sess *termSession, p theme.Palette) {
	if sess == nil || sess.term == nil {
		return
	}
	if sess.appliedTheme != p.ID || sess.appliedDark != p.Dark {
		tt := p.BuildTerminalTheme()
		sess.term.SetTheme(tt, tt)
		sess.term.SetMinimumContrast(1.25)
		sess.appliedTheme = p.ID
		sess.appliedDark = p.Dark
	}
	font := a.terminalFontSpec(p)
	if sess.appliedFont != font.Family ||
		sess.appliedSize != font.Size ||
		sess.appliedWeight != font.Weight ||
		sess.appliedThicken != font.Thicken {
		sess.term.SetFont(font)
		sess.appliedFont = font.Family
		sess.appliedSize = font.Size
		sess.appliedWeight = font.Weight
		sess.appliedThicken = font.Thicken
	}
	curStyle := strings.ToLower(strings.TrimSpace(a.cfg.TerminalCursorStyle))
	if curStyle == "" {
		curStyle = "bar"
	}
	curBlink := a.cfg.TerminalCursorBlink
	if sess.appliedCursorStyle != curStyle || sess.appliedCursorBlink != curBlink {
		if sess.appliedCursorStyle != "" {
			sess.term.Feed([]byte(terminalCursorDECSCUSR(curStyle, curBlink)))
		}
		sess.appliedCursorStyle = curStyle
		sess.appliedCursorBlink = curBlink
	}
}

func (a *App) openTerminalLink(link, baseDir string) bool {
	raw := strings.TrimSpace(link)
	if raw == "" || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return false
	}
	pathPart := raw
	line, col := 1, 1
	// Parse trailing :line[:col]
	if parts := strings.Split(raw, ":"); len(parts) >= 2 {
		if n, err := strconv.Atoi(parts[len(parts)-1]); err == nil && n > 0 {
			if len(parts) >= 3 {
				if ln, err2 := strconv.Atoi(parts[len(parts)-2]); err2 == nil && ln > 0 {
					pathPart = strings.Join(parts[:len(parts)-2], ":")
					line, col = ln, n
				}
			}
			if pathPart == raw {
				pathPart = strings.Join(parts[:len(parts)-1], ":")
				line = n
			}
		}
	}
	abs := pathPart
	if !filepath.IsAbs(abs) {
		if baseDir != "" {
			abs = filepath.Join(baseDir, pathPart)
		} else if resolved := a.resolveTreeAbsPath(pathPart); resolved != "" {
			if _, err := os.Stat(resolved); err == nil {
				abs = resolved
			} else {
				abs = filepath.Join(a.activeProjectRoot(), pathPart)
			}
		} else {
			abs = filepath.Join(a.activeProjectRoot(), pathPart)
		}
	}
	abs = filepath.Clean(abs)
	if _, err := a.eng.GetOrOpenDocument(abs); err != nil {
		return false
	}
	a.navigateTo(abs, line, col)
	return true
}

func detectAvailableShells(defaultShell string) []shellProfile {
	var candidates []string
	if ds := strings.TrimSpace(defaultShell); ds != "" {
		candidates = append(candidates, ds)
	}
	if envShell := strings.TrimSpace(os.Getenv("SHELL")); envShell != "" {
		candidates = append(candidates, envShell)
	}
	if runtime.GOOS == "windows" {
		for _, bin := range []string{"pwsh.exe", "powershell.exe", "cmd.exe", "nu.exe", "bash.exe"} {
			if p, err := exec.LookPath(bin); err == nil {
				candidates = append(candidates, p)
			}
		}
		if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
			candidates = append(candidates, comspec)
		}
	} else {
		candidates = append(candidates,
			"/bin/zsh",
			"/opt/homebrew/bin/zsh",
			"/usr/local/bin/zsh",
			"/bin/bash",
			"/opt/homebrew/bin/bash",
			"/usr/local/bin/bash",
			"/opt/homebrew/bin/fish",
			"/usr/local/bin/fish",
			"/usr/bin/fish",
			"/opt/homebrew/bin/nu",
			"/usr/local/bin/nu",
			"/usr/bin/nu",
			"/opt/homebrew/bin/pwsh",
			"/usr/local/bin/pwsh",
			"/usr/bin/pwsh",
			"/bin/sh",
		)
		for _, bin := range []string{"zsh", "bash", "fish", "nu", "pwsh"} {
			if p, err := exec.LookPath(bin); err == nil {
				candidates = append(candidates, p)
			}
		}
	}

	seenPath := make(map[string]bool, len(candidates))
	out := make([]shellProfile, 0, 8)
	for _, raw := range candidates {
		cleaned := strings.TrimSpace(raw)
		if cleaned == "" {
			continue
		}
		if !filepath.IsAbs(cleaned) {
			if looked, err := exec.LookPath(cleaned); err == nil {
				cleaned = looked
			} else {
				continue
			}
		}
		cleaned = filepath.Clean(cleaned)
		if seenPath[cleaned] {
			continue
		}
		info, err := os.Stat(cleaned)
		if err != nil || info.IsDir() {
			continue
		}
		seenPath[cleaned] = true
		name := strings.TrimSuffix(filepath.Base(cleaned), ".exe")
		out = append(out, shellProfile{Name: name, Path: cleaned})
	}
	return out
}

func detectProjectVenv(dirs ...string) (venvDir, binDir, label string) {
	seen := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		for _, name := range []string{".venv", "venv"} {
			cand := filepath.Join(clean, name)
			info, err := os.Stat(cand)
			if err != nil || !info.IsDir() {
				continue
			}
			if runtime.GOOS == "windows" {
				scriptsDir := filepath.Join(cand, "Scripts")
				for _, act := range []string{"activate", "activate.bat", "Activate.ps1"} {
					if fi, err := os.Stat(filepath.Join(scriptsDir, act)); err == nil && !fi.IsDir() {
						return cand, scriptsDir, name
					}
				}
			} else {
				bDir := filepath.Join(cand, "bin")
				if fi, err := os.Stat(filepath.Join(bDir, "activate")); err == nil && !fi.IsDir() {
					return cand, bDir, name
				}
			}
		}
	}
	return "", "", ""
}

func buildVenvEnv(venvDir, binDir string) []string {
	if venvDir == "" || binDir == "" {
		return nil
	}
	sep := string(os.PathListSeparator)
	curPath := os.Getenv("PATH")
	var newPath string
	if curPath == "" {
		newPath = binDir
	} else if strings.HasPrefix(curPath, binDir+sep) || curPath == binDir {
		newPath = curPath
	} else {
		newPath = binDir + sep + curPath
	}
	return []string{
		"VIRTUAL_ENV=" + venvDir,
		"PATH=" + newPath,
	}
}

func resolveShellCommand(shellPath string) (resolved string, cmd []string) {
	raw := strings.TrimSpace(shellPath)
	if raw == "" {
		return "", nil
	}
	if !filepath.IsAbs(raw) {
		if looked, err := exec.LookPath(raw); err == nil {
			raw = looked
		} else {
			return "", nil
		}
	}
	cleaned := filepath.Clean(raw)
	info, err := os.Stat(cleaned)
	if err != nil || info.IsDir() {
		return "", nil
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(cleaned), ".exe"))
	switch base {
	case "zsh", "bash", "fish":
		return cleaned, []string{cleaned, "-l"}
	default:
		return cleaned, []string{cleaned}
	}
}

func (a *App) defaultShellBaseName() string {
	shellPath := strings.TrimSpace(a.cfg.DefaultShell)
	if shellPath == "" {
		shellPath = strings.TrimSpace(os.Getenv("SHELL"))
	}
	if shellPath == "" {
		switch runtime.GOOS {
		case "windows":
			return "pwsh"
		case "darwin":
			return "zsh"
		default:
			return "sh"
		}
	}
	base := strings.TrimSuffix(filepath.Base(shellPath), ".exe")
	if base == "" || base == "." {
		return "zsh"
	}
	return base
}

func (a *App) spawnTerminalSession(name string) *termSession {
	return a.spawnTerminalSessionInDir(name, a.activeProjectRoot())
}

func (a *App) spawnTerminalSessionInDir(name, dir string) *termSession {
	return a.spawnTerminalSessionWithShell(name, dir, "")
}

func (a *App) spawnTerminalSessionWithShell(name, dir, shellPath string) *termSession {
	return a.spawnTerminalSessionOpts(name, dir, terminalLaunch{shellPath: shellPath})
}

// recordExit atomically records the first terminal exit code.
// It returns true if this call transitioned the session from running to exited.
func (s *termSession) recordExit(code int) bool {
	if s == nil {
		return false
	}
	recorded := false
	s.recordExitOnce.Do(func() {
		if !s.exited.Load() {
			s.exitCode.Store(int32(code))
			s.exited.Store(true)
			recorded = true
		}
	})
	return recorded
}

// fireExitOnce guarantees that onExit is invoked at most once with the
// first recorded exit code.
func (s *termSession) fireExitOnce(code int) {
	if s == nil {
		return
	}
	s.recordExit(code)
	finalCode := int(s.exitCode.Load())
	s.exitOnce.Do(func() {
		if s.onExit != nil {
			s.onExit(finalCode)
		}
	})
}

func (a *App) postTerminalExitUI(fn func()) {
	if a == nil || fn == nil || a.winClosed.Load() {
		return
	}
	a.winMu.RLock()
	hasDispatcher := a.win != nil || a.testPostUIHook != nil
	a.winMu.RUnlock()
	if hasDispatcher {
		a.postUI(fn)
		return
	}
	fn()
}

func buildTerminalLaunchCommand(opts terminalLaunch, defaultShell string) (resolvedShell string, cmd []string) {
	if len(opts.argv) > 0 {
		cmd = append([]string(nil), opts.argv...)
		return opts.argv[0], cmd
	}
	resolvedShell = strings.TrimSpace(opts.shellPath)
	if opts.script != "" {
		// Pass the reviewed script as one argument. Pasting it as keystrokes
		// would let a login shell reinterpret tabs, comments and newlines.
		return resolvedShell, []string{resolvedShell, "-c", opts.script}
	}
	if resolvedShell == "" {
		resolvedShell = strings.TrimSpace(defaultShell)
	}
	return resolveShellCommand(resolvedShell)
}

func buildTerminalLaunchEnv(opts terminalLaunch, cfg config.Settings, dir, rootDir string) (env []string, venvName string, shellIntegration bool) {
	shellIntegration = cfg.TerminalShellIntegration && !opts.skipAutoVenv && len(opts.argv) == 0
	if !opts.skipAutoVenv {
		if opts.forceVenv || cfg.TerminalShellIntegration {
			if venvDir, binDir, vLabel := detectProjectVenv(dir, rootDir); venvDir != "" {
				env = append(env, buildVenvEnv(venvDir, binDir)...)
				venvName = vLabel
			}
		}
		if prompt := strings.TrimSpace(cfg.TerminalPrompt); prompt != "" {
			env = append(env, "PS1="+cfg.TerminalPrompt)
		}
	}
	for _, kv := range opts.extraEnv {
		if strings.TrimSpace(kv) == "" {
			continue
		}
		env = append(env, kv)
	}
	return env, venvName, shellIntegration
}

func (a *App) spawnTerminalSessionOpts(name, dir string, opts terminalLaunch) *termSession {
	a.nextTermSeq++
	id := a.nextTermSeq
	rootDir := ""
	if a.eng != nil {
		rootDir = a.activeProjectRoot()
	}
	if dir == "" {
		dir = rootDir
	}

	resolvedShell, cmd := buildTerminalLaunchCommand(opts, a.cfg.DefaultShell)
	scripted := len(opts.argv) == 0 && opts.script != ""
	keepOpen := scripted || opts.keepOpenOnExit

	baseName := a.defaultShellBaseName()
	if resolvedShell != "" {
		if b := strings.TrimSuffix(filepath.Base(resolvedShell), ".exe"); b != "" && b != "." {
			baseName = b
		}
	}
	if scripted {
		baseName = "AI · " + baseName
	}

	extraEnv, venvName, shellIntegration := buildTerminalLaunchEnv(opts, a.cfg, dir, rootDir)

	if name == "" {
		if opts.forceVenv && venvName != "" {
			name = baseName + " · " + venvName
		} else {
			exists := false
			for _, s := range a.termSessions {
				if s.name == baseName {
					exists = true
					break
				}
			}
			if !exists {
				name = baseName
			} else {
				name = fmt.Sprintf("%s %d", baseName, id)
			}
		}
	}

	p := a.terminalSpawnPalette()
	termTheme := p.BuildTerminalTheme()
	font := a.terminalFontSpec(p)
	curStyleName := strings.ToLower(strings.TrimSpace(a.cfg.TerminalCursorStyle))
	if curStyleName == "" {
		curStyleName = "bar"
	}
	curBlink := a.cfg.TerminalCursorBlink

	sess := &termSession{
		id:                 id,
		name:               name,
		shellPath:          resolvedShell,
		scripted:           scripted,
		keepOpenOnExit:     keepOpen,
		venvName:           venvName,
		opID:               opts.opID,
		onExit:             opts.onExit,
		appliedTheme:       p.ID,
		appliedDark:        p.Dark,
		appliedFont:        font.Family,
		appliedSize:        font.Size,
		appliedWeight:      font.Weight,
		appliedThicken:     font.Thicken,
		appliedCursorStyle: curStyleName,
		appliedCursorBlink: curBlink,
	}
	term, err := terminal.New(terminal.Options{
		Command:          cmd,
		Dir:              dir,
		Env:              extraEnv,
		ShellIntegration: shellIntegration,
		Theme:            termTheme,
		DarkTheme:        termTheme,
		Font:             font,
		Cursor:           terminalCursorStyle(curStyleName),
		NoBlink:          !curBlink,
		OpenLink: func(link string) bool {
			return a.openTerminalLink(link, dir)
		},
		OnTitle: func(title string) {
			sess.liveTitle.Store(strings.TrimSpace(title))
		},
		OnSearch: func(terminal.SearchStatus) {
			if w := a.windowSnapshot(); w != nil {
				w.Invalidate()
			}
		},
		OnExit: func(code int) {
			sess.recordExit(code)
			a.postUI(func() {
				if !keepOpen {
					a.closeTerminalSession(id)
				} else if scripted && a.findTermSession(id) != nil {
					a.scheduleGitRefreshFromWatcher()
				}
				sess.fireExitOnce(code)
			})
		},
	})
	if err != nil {
		sess.err = err.Error()
		sess.recordExit(-1)
	} else {
		term.SetMinimumContrast(1.25)
		sess.term = term
	}
	a.termSessions = append(a.termSessions, sess)
	a.activeTermID = id
	if err != nil && sess.onExit != nil {
		a.postTerminalExitUI(func() {
			sess.fireExitOnce(-1)
		})
	}
	return sess
}

func (a *App) spawnMCPAuthTerminal(title, workDir string, argv []string, extraEnv []string, opID uint64, onExit func(exitCode int)) *termSession {
	if a == nil || len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil
	}
	a.openTerminalPanel()
	workDir = strings.TrimSpace(workDir)
	if workDir == "" && a.eng != nil {
		workDir = a.activeProjectRoot()
	}
	return a.spawnTerminalSessionOpts(strings.TrimSpace(title), workDir, terminalLaunch{
		argv:           argv,
		extraEnv:       extraEnv,
		skipAutoVenv:   true,
		keepOpenOnExit: true,
		opID:           opID,
		onExit:         onExit,
	})
}

func (a *App) cancelMCPAuthTerminal(opID uint64) bool {
	if a == nil || opID == 0 {
		return false
	}
	for i, s := range a.termSessions {
		if s != nil && s.opID == opID && !s.exited.Load() {
			a.closeTerminalSessionAt(i)
			return true
		}
	}
	return false
}

func (a *App) cancelAllMCPAuthTerminals() {
	if a == nil {
		return
	}
	var ids []int
	for _, s := range a.termSessions {
		if s != nil && s.opID != 0 && !s.exited.Load() {
			ids = append(ids, s.id)
		}
	}
	for _, id := range ids {
		a.closeTerminalSession(id)
	}
}

func (a *App) hasRunningMCPAuthTerminal(opID uint64) bool {
	if a == nil || opID == 0 {
		return false
	}
	for _, s := range a.termSessions {
		if s != nil && s.opID == opID && !s.exited.Load() {
			return true
		}
	}
	return false
}

func (a *App) findTermSession(id int) *termSession {
	if id == 0 {
		return nil
	}
	for _, s := range a.termSessions {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (a *App) ensureTerminalSession() *termSession {
	if s := a.findTermSession(a.activeTermID); s != nil {
		return s
	}
	if len(a.termSessions) > 0 {
		a.activeTermID = a.termSessions[0].id
		return a.termSessions[0]
	}
	return a.spawnTerminalSession(a.defaultShellBaseName())
}

func (a *App) closeTerminalSession(id int) {
	for i, s := range a.termSessions {
		if s != nil && s.id == id {
			a.closeTerminalSessionAt(i)
			return
		}
	}
}

func (a *App) closeTerminalSessionAt(i int) {
	if i < 0 || i >= len(a.termSessions) {
		return
	}
	s := a.termSessions[i]
	id := 0
	notifyExit := false
	if s != nil {
		id = s.id
		if s.opID != 0 || s.onExit != nil {
			notifyExit = s.recordExit(-1)
		}
		if s.term != nil {
			_ = s.term.Close()
		}
	}
	copy(a.termSessions[i:], a.termSessions[i+1:])
	a.termSessions[len(a.termSessions)-1] = nil
	a.termSessions = a.termSessions[:len(a.termSessions)-1]
	if id != 0 && a.termSplitID == id {
		a.termSplitID = 0
		a.termSplitOpen = false
	}
	if id != 0 && a.activeTermID == id {
		if a.termSplitOpen && a.termSplitID != 0 && a.findTermSession(a.termSplitID) != nil {
			a.activeTermID = a.termSplitID
			a.termSplitID = 0
			a.termSplitOpen = false
		} else if len(a.termSessions) > 0 {
			a.activeTermID = a.termSessions[len(a.termSessions)-1].id
		} else {
			a.activeTermID = 0
		}
	}
	if len(a.termSessions) < 2 {
		a.termSplitOpen = false
		a.termSplitID = 0
	}
	if notifyExit {
		s.fireExitOnce(-1)
	}
}

func (a *App) closeOtherTerminals(keepID int) {
	var kept []*termSession
	var closed []*termSession
	for _, s := range a.termSessions {
		if s != nil && s.id == keepID {
			kept = append(kept, s)
		} else if s != nil {
			if s.opID != 0 || s.onExit != nil {
				if s.recordExit(-1) {
					closed = append(closed, s)
				}
			}
			if s.term != nil {
				_ = s.term.Close()
			}
		}
	}
	a.termSessions = kept
	a.activeTermID = keepID
	a.termSplitOpen = false
	a.termSplitID = 0
	for _, s := range closed {
		s.fireExitOnce(-1)
	}
}

func (a *App) closeAllTerminals() {
	sessions := a.termSessions
	a.termSessions = nil
	a.activeTermID = 0
	a.termSplitOpen = false
	a.termSplitID = 0
	a.termSearchOpen = false
	a.termSearchQuery = ""
	var notify []*termSession
	for _, s := range sessions {
		if s == nil {
			continue
		}
		if s.opID != 0 || s.onExit != nil {
			if s.recordExit(-1) {
				notify = append(notify, s)
			}
		}
		if s.term != nil {
			_ = s.term.Close()
		}
	}
	for _, s := range notify {
		s.fireExitOnce(-1)
	}
}

func (a *App) toggleTerminalSplit() {
	if a.termSplitOpen {
		a.termSplitOpen = false
		return
	}
	primary := a.ensureTerminalSession()
	a.termSplitOpen = true
	if primary == nil {
		return
	}
	if sec := a.findTermSession(a.termSplitID); sec != nil && sec.id != primary.id {
		return
	}
	prevActive := primary.id
	sec := a.spawnTerminalSession("")
	a.termSplitID = sec.id
	a.activeTermID = prevActive
}

func (a *App) closeTerminalSearch() {
	a.termSearchOpen = false
	for _, s := range a.termSessions {
		if s.term != nil {
			s.term.EndSearch()
		}
		s.lastSearchQuery = ""
	}
}

func (a *App) cachedDetectedRunConfigs() []config.RunConfig {
	root := ""
	if a.eng != nil {
		root = strings.TrimSpace(a.eng.RootDir())
	}
	if root == "" {
		return nil
	}
	detectedRunConfigsMu.Lock()
	entry, ok := detectedRunConfigsCache[root]
	detectedRunConfigsMu.Unlock()
	if ok && time.Since(entry.checkedAt) < 5*time.Second {
		return entry.configs
	}
	cfgs := config.DetectProjectRunConfigs(root)
	detectedRunConfigsMu.Lock()
	detectedRunConfigsCache[root] = detectedRunConfigsCacheEntry{
		configs:   cfgs,
		checkedAt: time.Now(),
	}
	detectedRunConfigsMu.Unlock()
	return cfgs
}

func (a *App) mergedRunConfigs() []config.RunConfig {
	detected := a.cachedDetectedRunConfigs()
	out := make([]config.RunConfig, 0, len(a.runConfigs.Configs)+len(detected))
	seen := make(map[string]bool, len(a.runConfigs.Configs)+len(detected))
	for _, rc := range a.runConfigs.Configs {
		out = append(out, rc)
		seen[rc.Name] = true
	}
	for _, rc := range detected {
		if !seen[rc.Name] {
			out = append(out, rc)
			seen[rc.Name] = true
		}
	}
	return out
}

func (a *App) selectedTerminalRunConfig(all []config.RunConfig) (config.RunConfig, bool) {
	if len(all) == 0 {
		return config.RunConfig{}, false
	}
	if active := strings.TrimSpace(a.runConfigs.Active); active != "" {
		for _, rc := range all {
			if rc.Name == active {
				return rc, true
			}
		}
	}
	return all[0], true
}

func (a *App) runCommandInTerminal(title, cmdLine, workDir string) *termSession {
	a.showBottom = true
	a.bottomTab = bottomTerminal
	if workDir == "" && a.eng != nil {
		workDir = a.activeProjectRoot()
	}
	if strings.TrimSpace(title) == "" {
		title = "run"
	}
	sess := a.spawnTerminalSessionInDir(title, workDir)
	trimmed := strings.TrimSpace(cmdLine)
	if trimmed != "" && sess != nil && sess.term != nil {
		line := trimmed + "\n"
		go func(t *terminal.Terminal, cmd string) {
			time.Sleep(180 * time.Millisecond)
			t.Send([]byte(cmd))
		}(sess.term, line)
	}
	if trimmed != "" {
		a.statusMsg = a.tr("正在终端运行: ", "Running in terminal: ") + trimmed
	}
	return sess
}

func (a *App) runTaskInTerminal(rc config.RunConfig) {
	workDir := ""
	if a.eng != nil {
		workDir = a.eng.RootDir()
	}
	if wd := rc.EffectiveWorkDir(); wd != "" {
		if filepath.IsAbs(wd) {
			workDir = wd
		} else if workDir != "" {
			workDir = filepath.Join(workDir, wd)
		} else {
			workDir = wd
		}
	}
	rcCopy := rc
	kind := rcCopy.EffectiveKind()
	// Same rule as DebugLaunch: add -mod=readonly for an out-of-sync vendor/ unless the
	// user already chose a -mod= mode, keeping any other build flags.
	if (kind == "go-run" || kind == "go-test" || kind == "go-build") &&
		!strings.Contains(rcCopy.BuildFlags, "-mod=") &&
		a.eng != nil && a.eng.UsesModReadonly() {
		rcCopy.BuildFlags = strings.TrimSpace(strings.TrimSpace(rcCopy.BuildFlags) + " -mod=readonly")
	}
	title := strings.TrimSpace(rc.Name)
	if title == "" {
		title = "run"
	}
	a.runCommandInTerminal(title, rcCopy.ShellCommand(), workDir)
}

func (a *App) terminalSearchTarget(c *ui.Context, primary, secondary *termSession, isSplit bool) *termSession {
	if primary != nil && primary.viewHandle.FocusWithin(c) {
		primary.searchTarget = true
		if secondary != nil {
			secondary.searchTarget = false
		}
	} else if isSplit && secondary != nil && secondary.viewHandle.FocusWithin(c) {
		secondary.searchTarget = true
		if primary != nil {
			primary.searchTarget = false
		}
	}
	if isSplit && secondary != nil && secondary.searchTarget {
		return secondary
	}
	return primary
}

// bottomDrawerView renders a unified Dockable Panel Island Card where the top
// tool tab strip (Terminal, Debug, Problems, Tests, Profiler, MCP, Usages, Logs)
// stays consistently visible across every tab so switching to Terminal never
// hides the other tool tabs.
func (a *App) bottomDrawerView(c *ui.Context, p theme.Palette) {
	diags, _ := a.eng.Diagnostics(context.Background(), "")
	dbg, _ := a.eng.DebugState(context.Background())

	ui.Column(c.Key("panel-card")).Fill().Background(p.CardBg).Radius(theme.RadiusIsland).
		BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
		a.toolDrawerHeaderView(c, p, diags, dbg)

		switch a.bottomTab {
		case bottomDeveloper:
			a.developerPanel(c, p)
		case bottomPlugin:
			a.surfacePanelView(c, p, a.plugins.bottomPanel)
		case bottomTerminal:
			a.terminalIslandView(c, p, diags, dbg)
		case bottomGitLog:
			a.gitLogPanelView(c, p)
		case bottomDebug:
			a.debugPanelView(c, p, dbg)
		case bottomProblems:
			a.problemsPanelView(c, p, diags)
		case bottomTests:
			a.testsPanelView(c, p)
		case bottomProfiler:
			a.profilerPanelView(c, p)
		case bottomMCP:
			a.mcpPanelView(c, p)
		case bottomUsages:
			a.usagesPanelView(c, p)
		case bottomLogs:
			a.logsPanelView(c, p)
		case bottomHierarchy:
			a.hierarchyPanelView(c, p)
		}
	})
}

func (a *App) resolveSplitSessions() (primary, secondary *termSession, isSplit bool) {
	primary = a.ensureTerminalSession()
	if a.termSplitOpen && primary != nil {
		secondary = a.findTermSession(a.termSplitID)
		if secondary == nil || secondary.id == primary.id {
			for _, s := range a.termSessions {
				if s.id != primary.id {
					secondary = s
					break
				}
			}
		}
		isSplit = secondary != nil && secondary.id != primary.id
	}
	return primary, secondary, isSplit
}

// A completed script keeps its output instead of returning to a prompt. Keep
// its close button available even when it's the only terminal.
func (a *App) showTerminalSessionStrip(primary *termSession, split bool) bool {
	return len(a.termSessions) > 1 || split || primary != nil && (primary.scripted || primary.keepOpenOnExit)
}

func (a *App) terminalIslandView(c *ui.Context, p theme.Palette, diags []engineDiagnostic, dbg *dap.Snapshot) {
	primary, secondary, isSplit := a.resolveSplitSessions()
	searchTarget := a.terminalSearchTarget(c, primary, secondary, isSplit)

	termRoot := ui.Column(c.Key("term-island-root")).Grow(1).FillWidth().MinHeight(0)
	if termRoot.Shortcut(ui.Cmd, ui.KeyF) {
		wasOpen := a.termSearchOpen
		a.termSearchOpen = true
		a.findBarOpen = false
		if searchTarget != nil {
			if wasOpen {
				searchTarget.searchHandle.Focus(c)
				searchTarget.searchHandle.SelectAll(c)
			}
			if searchTarget.term != nil && a.termSearchQuery != "" {
				searchTarget.term.Search(a.termSearchQuery)
				searchTarget.lastSearchQuery = a.termSearchQuery
			}
		}
	}
	if a.termSearchOpen {
		if termRoot.Shortcut(0, ui.KeyEscape) {
			a.closeTerminalSearch()
			if searchTarget != nil && searchTarget.term != nil {
				searchTarget.viewHandle.Focus(c)
			}
		}
		if termRoot.Shortcut(ui.Cmd, ui.KeyG) && searchTarget != nil && searchTarget.term != nil {
			searchTarget.term.SearchNext()
		}
		if termRoot.Shortcut(ui.Cmd|ui.Shift, ui.KeyG) && searchTarget != nil && searchTarget.term != nil {
			searchTarget.term.SearchPrevious()
		}
	}

	termRoot.Children(func() {
		if a.showTerminalSessionStrip(primary, isSplit) {
			a.terminalSessionStripView(c, p, primary, secondary, isSplit)
			if len(a.termSessions) == 0 {
				return // The last tab closed. Don't spawn another shell this frame.
			}
		}
		a.terminalPanelView(c, p)
	})
}

func (a *App) terminalNewAndShellControls(c *ui.Context, p theme.Palette, primary *termSession, keyPrefix string) {
	// Borderless "+" button
	if wincIconBtn(c, p, keyPrefix+"-add", theme.IconPlus, 20, false, false, a.tr("新建终端", "New Terminal")) {
		a.spawnTerminalSession("")
	}

	// Borderless "⌄" Shell Profile Picker (detected system shells + Python .venv)
	shellBtn := ui.Row(c.Key(keyPrefix + "-shell-picker")).Width(18).Height(20).Shrink(0).
		Center().Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Transition(theme.HoverTransition()).Label(a.tr("选择 Shell 配置文件", "Select Shell Profile"))
	shellFG := p.TextMuted
	if shellBtn.Hovered() {
		shellBtn.Background(p.Hover)
		shellFG = p.Text
	}
	shellBtn.Children(func() {
		theme.DrawIcon(c, theme.IconChevD, 9.5, shellFG)
	})
	shellBtn.PopoverMenuButton(func(m *ui.Menu) {
		shells := detectAvailableShells(a.cfg.DefaultShell)
		defPath := ""
		if resolved, _ := resolveShellCommand(a.cfg.DefaultShell); resolved != "" {
			defPath = resolved
		} else if resolved, _ := resolveShellCommand(os.Getenv("SHELL")); resolved != "" {
			defPath = resolved
		}
		projRoot := a.activeProjectRoot()
		for _, sh := range shells {
			prof := sh
			it := m.Item(prof.Name).Subtitle(prof.Path)
			if defPath != "" && prof.Path == defPath {
				it.Trailing(a.tr("默认", "Default"))
			}
			if it.Chosen() {
				a.spawnTerminalSessionWithShell(prof.Name, projRoot, prof.Path)
			}
		}
		if venvDir, _, venvLabel := detectProjectVenv(projRoot); venvDir != "" {
			m.Separator()
			if m.Item(fmt.Sprintf("Python (%s)", venvLabel)).
				Subtitle(venvDir).
				Trailing(a.tr("虚拟环境", "venv")).
				Chosen() {
				a.spawnTerminalSessionOpts("", projRoot, terminalLaunch{forceVenv: true})
			}
		}
		m.Separator()
		if m.Item(a.tr("拆分终端", "Split Terminal")).Chosen() {
			a.toggleTerminalSplit()
		}
		if m.Item(a.tr("清空当前终端", "Clear Active Terminal")).
			Disabled(primary == nil || primary.term == nil).Chosen() {
			primary.term.ClearScreen()
			primary.term.ClearScrollback()
		}
	})
}

func (a *App) terminalActionControls(c *ui.Context, p theme.Palette, searchTarget *termSession) {
	allRunConfigs := a.mergedRunConfigs()
	activeRC, hasRC := a.selectedTerminalRunConfig(allRunConfigs)

	// Compact Run Configuration dropdown chip
	runLabel := a.tr("运行", "Run")
	if hasRC {
		runLabel = activeRC.Name
	}
	rcBtn := ui.Row(c.Key("term-runcfg-picker")).Height(22).Padding(0, 6).Gap(3).
		AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
		Transition(theme.HoverTransition()).Label(a.tr("选择运行配置", "Select Run Configuration"))
	rcFG := p.TextMuted
	if rcBtn.Hovered() {
		rcBtn.Background(p.Hover)
		rcFG = p.Text
	}
	rcBtn.Children(func() {
		ui.Text(c, runLabel).FontSize(11).TextColor(rcFG).MaxWidth(120).SingleLine().Ellipsis("…")
		theme.DrawIcon(c, theme.IconChevD, 9, p.TextDim)
	})
	rcBtn.PopoverMenuButton(func(m *ui.Menu) {
		if hasRC {
			editCurLabel := fmt.Sprintf(a.tr("编辑「%s」…", "Edit %q…"), activeRC.Name)
			if m.Item(editCurLabel).Chosen() {
				a.openRunConfigForEdit(activeRC)
			}
		}
		if m.Item(a.tr("编辑全部运行与调试配置…", "Edit Run / Debug Configurations…")).Chosen() {
			a.openRunConfigModal(nil)
		}
		if m.Item(a.tr("+ 新建运行/调试配置…", "+ New Run / Debug Configuration…")).Chosen() {
			a.newRunConfig()
		}
		m.Separator()
		if len(allRunConfigs) == 0 {
			m.Item(a.tr("未检测到项目任务", "No project tasks detected")).Disabled(true)
		} else {
			for _, item := range allRunConfigs {
				rc := item
				it := m.Item(rc.Name).Subtitle(rc.ShellCommand()).Checked(hasRC && rc.Name == activeRC.Name)
				if rc.AutoDetected {
					it.Trailing(a.tr("自动", "Auto"))
				}
				if it.Chosen() {
					a.runConfigs.Active = rc.Name
					if !rc.AutoDetected {
						a.persistRunConfigs()
					}
				}
			}
		}
	}, ui.PopoverMenuButtonOptions{At: ui.AnchorBottomEnd, Self: ui.AnchorTopEnd})

	// Crisp green ▶ Run button
	runTip := a.tr("运行项目", "Run Project")
	if hasRC {
		runTip = a.tr("运行: ", "Run: ") + activeRC.Name
	}
	if wincColoredIconBtn(c, p, "term-run-play", theme.IconPlay, 22, p.GitAdd, runTip) {
		if hasRC {
			a.runTaskInTerminal(activeRC)
		} else {
			a.runMainInTerminal(".")
		}
	}
	// Crisp Debug button right beside ▶ Run
	if !hasRC || isDelveDebuggable(activeRC) {
		dbgHint := a.shortcutHint(keymap.ActionDebugProject)
		dbgTip := fmt.Sprintf(a.tr("调试项目 (%s)", "Debug Project (%s)"), dbgHint)
		if hasRC {
			dbgTip = a.tr("调试: ", "Debug: ") + activeRC.Name
		}
		if wincColoredIconBtn(c, p, "term-run-debug", theme.IconDebug, 22, p.Accent, dbgTip) {
			if hasRC && isDelveDebuggable(activeRC) {
				a.debugRunConfig(activeRC)
			} else {
				a.debugDefaultProjectAction(a.currentTab())
			}
		}
	}

	wincSep(c, p)

	// Terminal Find toggle
	if wincIconBtn(c, p, "term-find-btn", theme.IconSearch, 22, a.termSearchOpen, false, a.withShortcutHint(a.tr("在终端中查找", "Find in Terminal"), keymap.ActionFind)) {
		if a.termSearchOpen {
			a.closeTerminalSearch()
			if searchTarget != nil && searchTarget.term != nil {
				searchTarget.viewHandle.Focus(c)
			}
		} else {
			a.termSearchOpen = true
			a.findBarOpen = false
			if searchTarget != nil && searchTarget.term != nil && a.termSearchQuery != "" {
				searchTarget.term.Search(a.termSearchQuery)
				searchTarget.lastSearchQuery = a.termSearchQuery
			}
		}
	}

	// Split Terminal Pane toggle (◫)
	if wincIconBtn(c, p, "term-split-btn", theme.IconSplit, 22, a.termSplitOpen, false, a.tr("拆分终端窗格", "Split Terminal Pane")) {
		a.toggleTerminalSplit()
	}
}

// terminalSessionStripView renders the terminal tabs and shell controls.
func (a *App) terminalSessionStripView(c *ui.Context, p theme.Palette, primary, secondary *termSession, isSplit bool) {
	ui.Row(c.Key("term-hdr")).Height(26).FillWidth().Shrink(0).Padding(0, 8).Gap(4).
		AlignItems(ui.Center).Background(p.GroupBg).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Border.Alpha(0.65)).Children(func() {
		ui.ScrollHorizontal(c.Key("term-pills-scroll")).Grow(1).MinWidth(0).FillHeight().
			Gap(3).AlignItems(ui.Center).Children(func() {
			var activateID, closeID, closeOthersID, splitWithID int
			var clearSess *termSession

			for _, s := range a.termSessions {
				sess := s
				isPrimary := sess.id == a.activeTermID
				isSecondary := isSplit && secondary != nil && sess.id == secondary.id

				pill := ui.Row(c.Key(fmt.Sprintf("tpill:%d", sess.id))).Height(20).Shrink(0).
					Gap(4).AlignItems(ui.Center).Radius(5).
					Cursor(ui.CursorPointer).Transition(theme.HoverTransition())

				tip, _ := sess.liveTitle.Load().(string)
				if tip == "" {
					tip = sess.name
				}
				if sess.venvName != "" {
					tip += " (" + sess.venvName + ")"
				}
				pill.Label(tip)

				hovered := pill.Hovered()
				showClose := isPrimary || isSecondary || hovered
				if showClose {
					pill.Padding(0, 4, 0, 7)
				} else {
					pill.Padding(0, 7)
				}
				if isPrimary {
					pill.Background(p.TabFill)
					if !p.Dark {
						pill.BorderWidth(1).BorderColor(p.TabEdge.Alpha(0.32))
					}
				} else if isSecondary {
					pill.Background(p.CurrentFile)
				} else if hovered {
					pill.Background(p.Hover)
				}

				var pillClosed bool
				pill.Children(func() {
					icCol := p.TextDim
					if isPrimary {
						icCol = p.Accent
					} else if isSecondary || hovered {
						icCol = p.TextMuted
					}
					theme.DrawIcon(c, theme.IconTerm, 10, icCol)

					lbl := ui.Text(c, sess.name).FontSize(11).MaxWidth(132).SingleLine().Ellipsis("…")
					if isPrimary {
						lbl.Bold().TextColor(p.Text)
					} else if isSecondary {
						lbl.TextColor(p.Text)
					} else {
						lbl.TextColor(p.TextMuted)
					}

					if sess.venvName != "" && !strings.Contains(sess.name, sess.venvName) {
						ui.Text(c, sess.venvName).FontSize(9).TextColor(p.GitAdd)
					}

					if showClose {
						cb := ui.Row(c.Key(fmt.Sprintf("tpill-close:%d", sess.id))).Width(14).Height(14).
							Center().Radius(3.5).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
							Label(a.tr("关闭终端 ", "Close terminal ") + sess.name)
						cbHovered := cb.Hovered()
						if cbHovered {
							cb.Background(p.Hover)
						}
						cb.Children(func() {
							xCol := p.TextMuted
							if cbHovered {
								xCol = p.Text
							}
							theme.DrawIcon(c, theme.IconClose, 8.5, xCol)
						})
						if cb.Clicked() {
							pillClosed = true
							closeID = sess.id
						}
					}
				})

				pill.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("新建终端", "New Terminal")).Chosen() {
						a.spawnTerminalSession("")
					}
					if m.Item(a.tr("在拆分窗格中打开", "Open in Split Pane")).Disabled(isSecondary).Chosen() {
						splitWithID = sess.id
					}
					if m.Item(a.tr("清空终端", "Clear Terminal")).Disabled(sess.term == nil).Chosen() {
						clearSess = sess
					}
					m.Separator()
					if m.Item(a.tr("关闭此终端", "Close Terminal")).Danger().Chosen() {
						closeID = sess.id
					}
					if m.Item(a.tr("关闭其他终端", "Close Other Terminals")).Disabled(len(a.termSessions) <= 1).Chosen() {
						closeOthersID = sess.id
					}
				})

				if pill.Clicked() && !pillClosed {
					activateID = sess.id
				}
			}

			if clearSess != nil && clearSess.term != nil {
				clearSess.term.ClearScreen()
				clearSess.term.ClearScrollback()
			}
			if splitWithID > 0 {
				if splitWithID == a.activeTermID {
					a.toggleTerminalSplit()
				} else {
					a.termSplitID = splitWithID
					a.termSplitOpen = true
				}
			}
			if closeOthersID > 0 {
				a.closeOtherTerminals(closeOthersID)
			}
			if closeID > 0 {
				wasLast := len(a.termSessions) <= 1
				a.closeTerminalSession(closeID)
				if wasLast {
					a.showBottom = false
					a.panelMax = false
				}
			} else if activateID > 0 {
				if isSplit && secondary != nil && activateID == secondary.id {
					secondary.viewHandle.Focus(c)
				} else {
					a.activeTermID = activateID
					if s := a.findTermSession(activateID); s != nil && s.term != nil {
						s.viewHandle.Focus(c)
					}
				}
			}

			a.terminalNewAndShellControls(c, p, primary, "term-hdr")
		})
	})
}

// toolDrawerHeaderView renders the unified 34px single-row header shared by ALL
// bottom drawer panels (Terminal, Debug, Problems, Tests, Profiler, MCP, Usages, Logs, Git Log).
func (a *App) toolDrawerHeaderView(c *ui.Context, p theme.Palette, diags []engineDiagnostic, dbg *dap.Snapshot) {
	ui.Row(c.Key("tool-hdr")).Height(34).FillWidth().Shrink(0).Padding(0, 8, 0, 8).Gap(6).
		AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		// Unified tool tabs (including Terminal first!) with matched-geometry sliding pill (.ZIndex(-1))
		ui.ScrollHorizontal(c.Key("tool-tabs-scroll")).Grow(1).MinWidth(0).FillHeight().
			Gap(2).AlignItems(ui.Center).Children(func() {
			tabBtn := func(idx int, key string, ic theme.IconSpec, label, badge string, badgeCol ui.Color, spinning bool) {
				active := a.bottomTab == idx
				b := ui.Row(c.Key("ptab:"+key)).Height(24).Shrink(0).Padding(0, 8).Gap(5).
					Radius(theme.RadiusRow).AlignItems(ui.Center).Cursor(ui.CursorPointer).
					Transition(theme.HoverTransition())
				if !active && b.Hovered() {
					b.Background(p.Hover)
				}
				b.Children(func() {
					if active {
						pill := ui.Box(c.Key("ptab-pill")).Absolute().Fill().ZIndex(-1).Radius(theme.RadiusRow).
							Background(p.CurrentFile).BorderWidth(1).BorderColor(p.Border).
							Transition(theme.PillMatchTransition(segPillMatch{Key: "tool-panel-tab"}))
						if !p.Dark {
							pill.Background(p.CardBg).Shadow(0, 1, 2, 0, ui.RGBA(0, 0, 0, 0.06))
						}
					}
					if spinning {
						loading.Arc(c, loading.Options{Size: 11, Color: p.Accent})
					} else {
						icCol := p.TextMuted
						if active {
							if idx == bottomTerminal {
								icCol = p.GitAdd
							} else {
								icCol = p.Accent
							}
						}
						theme.DrawIcon(c, ic, 12, icCol)
					}
					txt := ui.Text(c, label).FontSize(11.5)
					if active {
						txt.Bold().TextColor(p.Text)
					} else {
						txt.TextColor(p.TextMuted)
					}
					if badge != "" {
						ui.Row(c).Height(15).Padding(0, 5).Center().Radius(7.5).
							Background(badgeCol.Alpha(0.16)).Children(func() {
							ui.Text(c, badge).FontSize(9.5).Bold().TextColor(badgeCol)
						})
					}
				})
				if b.Clicked() {
					a.bottomTab = idx
				}
			}

			termBadge := ""
			if len(a.termSessions) > 1 {
				termBadge = fmt.Sprintf("%d", len(a.termSessions))
			}
			tabBtn(bottomTerminal, "term", theme.IconTerm, a.tr("终端", "Terminal"), termBadge, p.TextMuted, false)
			if d := a.plugins.developer; d != nil {
				tabBtn(bottomDeveloper, "plugin-development", theme.IconPluginCenter, a.tr("插件开发", "Plugin Development"), "", p.Accent, d.busy)
			}
			if panel := a.plugins.panels[a.plugins.bottomPanel]; panel != nil {
				tabBtn(bottomPlugin, "user-panel", theme.IconPluginCenter, panel.reg.Value.Title, "", p.Accent, false)
			}

			if a.bottomTab == bottomGitLog {
				gitBadge := ""
				if len(a.gitCommits) > 0 {
					gitBadge = fmt.Sprintf("%d", len(a.gitCommits))
				}
				tabBtn(bottomGitLog, "git", theme.IconGit, a.tr("Git 日志", "Git Log"), gitBadge, p.TextMuted, false)
			} else if a.cfg.ModuleEnabled("git") && a.gitStatus.IsRepo {
				gb := ui.Row(c.Key("ptab:git-switch")).Height(24).Shrink(0).Padding(0, 8).Gap(5).
					Radius(theme.RadiusRow).AlignItems(ui.Center).Cursor(ui.CursorPointer).
					Tooltip(a.withShortcutHint(a.tr("切换到 Git 日志", "Switch to Git Log"), keymap.ActionGitLog)).
					Transition(theme.HoverTransition())
				if gb.Hovered() {
					gb.Background(p.Hover)
				}
				gb.Children(func() {
					theme.DrawIcon(c, theme.IconGit, 12, p.TextMuted)
					ui.Text(c, "Git").FontSize(11.5).TextColor(p.TextMuted)
				})
				if gb.Clicked() {
					a.openGitLogPanel()
				}
			}

			dbgBadge := ""
			dbgBadgeCol := p.Accent
			dbgSpinning := false
			if dbg != nil {
				switch dbg.State {
				case "starting":
					dbgBadge = a.tr("启动中", "starting")
					dbgBadgeCol = p.Accent
					dbgSpinning = true
				case "running":
					dbgBadge = a.tr("运行中", "running")
					dbgBadgeCol = p.Success
					dbgSpinning = true
				case "paused":
					dbgBadge = a.tr("已暂停", "paused")
					dbgBadgeCol = p.Warning
				case "error":
					dbgBadge = a.tr("失败", "error")
					dbgBadgeCol = p.Error
				}
			}
			tabBtn(bottomDebug, "dbg", theme.IconDebug, a.tr("调试", "Debug"), dbgBadge, dbgBadgeCol, dbgSpinning)

			probBadge := ""
			probCol := p.Warning
			if len(diags) > 0 {
				probBadge = fmt.Sprintf("%d", len(diags))
				errs, _ := a.eng.DiagnosticCounts()
				if errs > 0 {
					probCol = p.Error
				}
			}
			tabBtn(bottomProblems, "prob", theme.IconAlert, a.tr("问题", "Problems"), probBadge, probCol, false)

			testsBadge := ""
			testsCol := p.GitAdd
			if rep := a.eng.LastTestReport(); rep != nil && len(rep.Cases) > 0 {
				testsBadge = fmt.Sprintf("%d/%d", rep.Passed, len(rep.Cases))
				if rep.Failed > 0 {
					testsCol = p.Error
				}
			}
			tabBtn(bottomTests, "tests", theme.IconTest, a.tr("测试", "Tests"), testsBadge, testsCol, a.testRunning)

			tabBtn(bottomProfiler, "prof", theme.IconProfiler, a.tr("性能", "Profiler"), "", p.TextMuted, a.isProfilingActive())

			mcpLogs := a.eng.MCPActivity()
			mcpBadge := ""
			mcpCol := p.AIViolet
			if a.eng.PendingPermission() != nil {
				mcpBadge = "!"
				mcpCol = p.Warning
			} else if len(mcpLogs) > 0 {
				mcpBadge = fmt.Sprintf("%d", len(mcpLogs))
			}
			tabBtn(bottomMCP, "mcp", theme.IconAI, "MCP", mcpBadge, mcpCol, false)

			if len(a.usagesItems) > 0 || a.bottomTab == bottomUsages {
				tabBtn(bottomUsages, "usages", theme.IconSearch, a.tr("用法", "Usages"), fmt.Sprintf("%d", len(a.usagesItems)), p.Accent, false)
			}
			if len(a.hierRoots) > 0 || a.hierLoading || a.bottomTab == bottomHierarchy {
				hierLbl := a.tr("层级", "Hierarchy")
				if a.hierMode == "call" {
					hierLbl = a.tr("调用层级", "Call Hierarchy")
				} else if a.hierMode == "type" {
					hierLbl = a.tr("类型层级", "Type Hierarchy")
				}
				hierBadge := ""
				if len(a.hierRoots) > 0 {
					hierBadge = fmt.Sprintf("%d", len(a.hierRoots))
				}
				tabBtn(bottomHierarchy, "hierarchy", theme.IconSymbol, hierLbl, hierBadge, p.AIViolet, false)
			}

			totalLogErrs, unreadLogErrs := a.eng.ErrorLogCount()
			logsBadge := ""
			logsCol := p.TextDim
			if unreadLogErrs > 0 {
				logsBadge = fmt.Sprintf("%d", unreadLogErrs)
				logsCol = p.Error
			} else if totalLogErrs > 0 {
				logsBadge = fmt.Sprintf("%d", totalLogErrs)
				logsCol = p.Warning
			}
			tabBtn(bottomLogs, "logs", theme.IconInfo, a.tr("日志", "Logs"), logsBadge, logsCol, false)
		})

		// Contextual actions + dock/max/collapse controls
		ui.Row(c.Key("tool-hdr-right")).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
			if a.bottomTab == bottomTerminal {
				primary, secondary, isSplit := a.resolveSplitSessions()
				searchTarget := a.terminalSearchTarget(c, primary, secondary, isSplit)
				if !a.showTerminalSessionStrip(primary, isSplit) {
					a.terminalNewAndShellControls(c, p, primary, "term-top")
					wincSep(c, p)
				}
				a.terminalActionControls(c, p, searchTarget)
				wincSep(c, p)
			}
			if a.bottomTab == bottomGitLog && a.gitStatus.IsRepo {
				a.gitLogSyncButtons(c, p, "panel-gl")
				wincSep(c, p)
				if wincIconBtn(c, p, "gitlog-bt-toggle", theme.IconSidebar, 22, a.branchTreeOpen, false, a.tr("展开/折叠分支树", "Toggle Branch Tree")) {
					a.branchTreeOpen = !a.branchTreeOpen
				}
				if wincIconBtn(c, p, "gitlog-new-br", theme.IconPlus, 22, false, false, a.tr("新建分支", "New Branch")) {
					a.openNewBranchForm(false)
				}
				if wincIconBtn(c, p, "gitlog-refresh", theme.IconRefresh, 22, false, false, a.tr("刷新提交历史", "Refresh Git Log")) {
					a.refreshGit()
				}
				wincSep(c, p)
			}
			dockIc := theme.IconDockR
			if a.cfg.PanelDockRight {
				dockIc = theme.IconPanel
			}
			if wincIconBtn(c, p, "panel-dock", dockIc, 22, a.cfg.PanelDockRight, false, a.tr("切换停靠：底部 ↔ 右侧", "Toggle Dock: Bottom ↔ Right")) {
				a.cfg.PanelDockRight = !a.cfg.PanelDockRight
				a.persistSettings()
			}
			if wincIconBtn(c, p, "panel-max", theme.IconMax, 22, a.panelMax, false, a.tr("最大化 / 还原面板", "Maximize / Restore Panel")) {
				a.panelMax = !a.panelMax
			}
			if wincIconBtn(c, p, "panel-collapse", theme.IconChevD, 22, false, false, a.withShortcutHint(a.tr("折叠面板", "Collapse Panel"), keymap.ActionToggleBottomPanel)) {
				a.showBottom = false
				a.panelMax = false
			}
		})
	})
}

func (a *App) activeTerminalSession() *termSession {
	if s := a.findTermSession(a.activeTermID); s != nil {
		return s
	}
	if len(a.termSessions) > 0 {
		return a.termSessions[0]
	}
	return nil
}

func (a *App) terminalPanelView(c *ui.Context, p theme.Palette) {
	primary, secondary, isSplit := a.resolveSplitSessions()
	a.syncTerminalAppearance(primary, p)
	if isSplit {
		a.syncTerminalAppearance(secondary, p)
	}
	searchTarget := a.terminalSearchTarget(c, primary, secondary, isSplit)

	body := ui.Column(c.Key("term-body")).Grow(1).FillWidth().MinHeight(0)
	refresh := ui.Local(body, "terminal-refresh", func() terminalRefresh {
		return terminalRefresh{invalidate: c.Services().Invalidate}
	})
	refresh.frame(c.WindowActive(), c.WindowHidden())
	body.Children(func() {
		// Sleek 28px In-Terminal Find Strip (⌘F / 🔍)
		if a.termSearchOpen {
			a.terminalSearchStrip(c, p, searchTarget, isSplit)
		}

		// Live Ghostty Terminal Stage (single pane or horizontal split side-by-side)
		ui.Row(c.Key("term-stage")).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			a.renderTerminalPane(c, p, primary, "term-pane-primary", isSplit, refresh)
			if isSplit {
				ui.Box(c.Key("term-split-div")).Width(1).Shrink(0).FillHeight().Background(p.Border)
				a.renderTerminalPane(c, p, secondary, "term-pane-split", true, refresh)
			}
		})
	})
}

func (a *App) terminalSearchStrip(c *ui.Context, p theme.Palette, target *termSession, isSplit bool) {
	if target != nil && target.term != nil && a.termSearchQuery != target.lastSearchQuery {
		target.lastSearchQuery = a.termSearchQuery
		if a.termSearchQuery == "" {
			target.term.EndSearch()
		} else {
			target.term.Search(a.termSearchQuery)
		}
	}

	var st terminal.SearchStatus
	if target != nil && target.term != nil {
		st = target.term.SearchStatus()
	}

	ui.Row(c.Key("term-search-strip")).Height(28).FillWidth().Padding(0, 8).Gap(6).
		AlignItems(ui.Center).Background(p.GroupBg).
		BorderWidth(1, 0, 1, 0).BorderColor(p.Border).Children(func() {
		theme.DrawIcon(c, theme.IconSearch, 11.5, p.TextDim)

		if isSplit && target != nil {
			ui.Row(c).Height(18).Padding(0, 5).Center().Radius(4).Background(p.Hover).Children(func() {
				ui.Text(c, target.name).FontSize(10).TextColor(p.TextMuted).MaxWidth(76).SingleLine().Ellipsis("…")
			})
		}

		inp := ui.TextInput(c.Key("term-search-input"), &a.termSearchQuery).
			AutoFocus().Grow(1).MinWidth(80).Height(22).
			Placeholder(a.tr("在终端输出中查找...", "Find in terminal..."))
		if target != nil {
			inp.Bind(&target.searchHandle)
		}
		if inp.Shortcut(ui.Shift, ui.KeyEnter) && target != nil && target.term != nil && a.termSearchQuery != "" {
			target.term.SearchPrevious()
		} else if inp.Submitted() && target != nil && target.term != nil && a.termSearchQuery != "" {
			target.term.SearchNext()
		}

		if a.termSearchQuery != "" {
			if st.Searching {
				ui.Row(c).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
					loading.Arc(c, loading.Options{Size: 10, Color: p.Accent})
					ui.Textf(c, "%d…", st.Total).FontSize(10.5).TextColor(p.TextDim)
				})
			} else if st.Total > 0 {
				ui.Textf(c, "%d / %d", st.Selected, st.Total).FontSize(10.5).TextColor(p.TextMuted)
			} else {
				ui.Text(c, a.tr("无匹配", "No matches")).FontSize(10.5).TextColor(p.Error.Alpha(0.85))
			}
		}

		noMatches := target == nil || target.term == nil || st.Total == 0
		if wincIconBtn(c, p, "term-search-prev", theme.IconPush, 20, false, noMatches, a.withShortcutHint(a.tr("上一个匹配", "Previous Match"), keymap.ActionFindPrev)) {
			target.term.SearchPrevious()
		}
		if wincIconBtn(c, p, "term-search-next", theme.IconPull, 20, false, noMatches, a.withShortcutHint(a.tr("下一个匹配", "Next Match"), keymap.ActionFindNext)) {
			target.term.SearchNext()
		}
		if wincIconBtn(c, p, "term-search-close", theme.IconClose, 20, false, false, a.tr("关闭查找 (Esc)", "Close Find (Esc)")) {
			a.closeTerminalSearch()
			if target != nil && target.term != nil {
				target.viewHandle.Focus(c)
			}
		}
	})
}

func (a *App) renderTerminalPane(c *ui.Context, p theme.Palette, sess *termSession, keyPrefix string, isSplit bool, refresh *terminalRefresh) {
	pane := ui.Box(c.Key(keyPrefix)).Grow(1).MinWidth(0).FillHeight().Background(p.CardBg)
	hovered := pane.Hovered()
	focused := sess != nil && sess.viewHandle.FocusWithin(c)

	var closeSplit bool
	pane.Children(func() {
		if sess == nil || sess.err != "" {
			msg := a.tr("终端暂不可用", "Terminal unavailable")
			if sess != nil && sess.err != "" {
				msg = sess.err
			}
			ui.Column(c).Fill().Center().Gap(6).Children(func() {
				theme.DrawIcon(c, theme.IconTerm, 20, p.TextDim)
				ui.Text(c, a.tr("终端暂不可用", "Terminal Unavailable")).FontSize(12.5).Bold().TextColor(p.Text)
				ui.Text(c, msg).FontSize(11.5).TextColor(p.TextMuted)
			})
		} else if sess.term != nil {
			ui.Box(c.Key(keyPrefix+":inner")).Fill().Padding(4, 10, 8, 10).Children(func() {
				view := terminal.View(c.Key(fmt.Sprintf("term-view-%d", sess.id)), sess.term).
					Bind(&sess.viewHandle).Fill()
				bindTerminalDraw(view, sess.term, refresh)
			})
		}

		// Subtle top focus accent hairline in split mode
		if isSplit {
			barCol := ui.Transparent
			if focused {
				barCol = p.Accent.Alpha(0.60)
			}
			ui.Box(c.Key(keyPrefix + ":focusbar")).Absolute().Top(0).Left(0).Right(0).Height(1.5).
				Background(barCol).Transition(theme.HoverTransition())
		}

		// Tiny hover × button to close the split pane cleanly
		if isSplit && sess != nil && hovered {
			cb := ui.Row(c.Key(keyPrefix + ":close")).Absolute().Top(4).Right(6).
				Width(18).Height(18).Center().Radius(4).Cursor(ui.CursorPointer).
				Transition(theme.HoverTransition()).Label(a.tr("关闭此拆分终端", "Close Split Pane"))
			cbHover := cb.Hovered()
			if cbHover {
				cb.Background(p.Hover)
			} else {
				cb.Background(p.GroupBg.Alpha(0.85))
			}
			cb.Children(func() {
				col := p.TextMuted
				if cbHover {
					col = p.Text
				}
				theme.DrawIcon(c, theme.IconClose, 9.5, col)
			})
			if cb.Clicked() {
				closeSplit = true
			}
		}
	})

	if closeSplit && sess != nil {
		a.closeTerminalSession(sess.id)
		return
	}
	if pane.Clicked() && sess != nil && sess.term != nil {
		sess.viewHandle.Focus(c)
	}
}

func (a *App) debugPanelView(c *ui.Context, p theme.Palette, dbg *dap.Snapshot) {
	state := "idle"
	if dbg != nil && dbg.State != "" {
		state = dbg.State
	}
	a.syncDebugSubTabState(dbg, state)
	a.syncDebugVarState(dbg, state)

	ui.Column(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		// Persistent top Debug Control Bar — always visible so users can switch
		// Debugger/Console/Split, restart, pause, step, or edit run configs from any view.
		a.debugToolbarView(c, p, dbg, state)

		switch state {
		case "idle":
			a.debugConsoleMounted = false
			a.debugIdleView(c, p)
			return
		case "starting":
			a.debugConsoleMounted = false
			a.debugStartingView(c, p, dbg)
			return
		case "error":
			a.debugConsoleMounted = false
			a.debugErrorView(c, p, dbg)
			return
		}

		if a.debugSubTabSplit {
			// Wide-screen side-by-side Split: Debugger (left) + Console (right)
			ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
				ui.Column(c).Grow(11).MinWidth(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
					a.debugDebuggerView(c, p, dbg, true)
				})
				ui.Column(c).Grow(9).MinWidth(0).Children(func() {
					a.debugConsoleView(c, p, dbg)
				})
			})
			return
		}

		if a.debugSubTab == "console" {
			a.debugConsoleView(c, p, dbg)
			return
		}
		a.debugConsoleMounted = false
		a.debugDebuggerView(c, p, dbg, false)
	})
}

// debugDebuggerView renders IDEA's Debugger sub-tab: Goroutines + Call Stack on
// the left, and a spacious Variables & Evaluate pane on the right.
func (a *App) debugDebuggerView(c *ui.Context, p theme.Palette, dbg *dap.Snapshot, compact bool) {
	dbgState := "idle"
	if dbg != nil && dbg.State != "" {
		dbgState = dbg.State
	}
	a.syncDebugVarState(dbg, dbgState)

	stackColW := float32(288)
	if compact {
		stackColW = 210
	}
	ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left Column: Goroutines + Call Stack
		ui.Column(c).Width(stackColW).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
			// Goroutines filter, grouping & selector chips (when present)
			if len(dbg.Goroutines) > 0 {
				filteredGors, hiddenSys := filterGoroutines(dbg.Goroutines, a.dbgShowSystemGoroutines, a.dbgGoroutineSearch)
				ui.Column(c.Key("dbg-goroutines-sec")).FillWidth().Padding(6, 8).Gap(5).Background(p.GroupBg).
					BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
						hdr := fmt.Sprintf("Goroutines (%d)", len(filteredGors))
						if len(filteredGors) != len(dbg.Goroutines) {
							hdr = fmt.Sprintf("Goroutines (%d/%d)", len(filteredGors), len(dbg.Goroutines))
						}
						ui.Text(c, hdr).FontSize(10.5).Bold().TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if searchOptChip(c, p, "dbg-gor-group", a.tr("分组", "Group"), a.dbgGoroutineGrouped, a.tr("按函数/位置分组显示 Goroutines", "Group goroutines by function/location")) {
							a.dbgGoroutineGrouped = !a.dbgGoroutineGrouped
						}
					})

					ui.TextInput(c.Key("dbg-gor-search"), &a.dbgGoroutineSearch).
						FillWidth().Height(22).
						Placeholder(a.tr("筛选 Goroutines (G# / 名称 / 位置)...", "Filter goroutines (G# / name / loc)..."))

					if len(filteredGors) == 0 {
						emptyMsg := a.tr("无匹配的 Goroutine", "No matching goroutines")
						if hiddenSys > 0 && strings.TrimSpace(a.dbgGoroutineSearch) == "" {
							emptyMsg = fmt.Sprintf(a.tr("已隐藏 %d 个运行时协程（点击「运行时协程」显示）", "%d runtime goroutines hidden"), hiddenSys)
						}
						ui.Text(c, emptyMsg).FontSize(10.5).TextColor(p.TextDim).Padding(2, 2)
					} else if a.dbgGoroutineGrouped {
						groups := groupGoroutines(filteredGors)
						ui.Scroll(c.Key("dbg-gor-grouped-scroll")).MaxHeight(168).FillWidth().Children(func() {
							ui.Column(c).FillWidth().Gap(4).Children(func() {
								for gi, grp := range groups {
									gItem := grp
									ui.Column(c.Key(fmt.Sprintf("dbg-gor-grp-%d-%s", gi, gItem.Key))).
										FillWidth().Padding(4, 6).Gap(3).Radius(theme.RadiusRow).
										Background(p.CardBg).BorderWidth(1).BorderColor(p.Border.Alpha(0.7)).Children(func() {
										ui.Textf(c, "%s (%d)", gItem.Key, len(gItem.Items)).
											FontSize(10.5).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
										ui.Row(c).Gap(4).Wrap().Children(func() {
											limit := len(gItem.Items)
											if limit > 24 {
												limit = 24
											}
											for i := 0; i < limit; i++ {
												a.renderGoroutineChip(c, p, dbg, gItem.Items[i], true)
											}
											if len(gItem.Items) > limit {
												ui.Textf(c, "+%d", len(gItem.Items)-limit).FontSize(9.5).TextColor(p.TextDim).Padding(2, 4)
											}
										})
									})
								}
							})
						})
					} else {
						ui.Scroll(c.Key("dbg-gor-flat-scroll")).MaxHeight(156).FillWidth().Children(func() {
							ui.Row(c).Gap(4).Wrap().Children(func() {
								limit := len(filteredGors)
								if limit > 48 {
									limit = 48
								}
								for i := 0; i < limit; i++ {
									a.renderGoroutineChip(c, p, dbg, filteredGors[i], false)
								}
								if len(filteredGors) > limit {
									ui.Textf(c, "+%d", len(filteredGors)-limit).FontSize(9.5).TextColor(p.TextDim).Padding(2, 4)
								}
							})
						})
					}
				})
			}

			ui.Row(c).Height(26).Padding(0, 10).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, "Call Stack (%d)", len(dbg.Stack)).FontSize(11).Bold().TextColor(p.TextMuted)
			})
			ui.Scroll(c).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(4, 6).Gap(2).Children(func() {
					if len(dbg.Stack) == 0 {
						ui.Text(c, a.tr("程序运行中（命中断点或点击「暂停」后显示调用栈）", "Running (pause or hit a breakpoint to inspect stack)")).
							FontSize(11).TextColor(p.TextDim).Padding(8, 6)
						return
					}
					for i, f := range dbg.Stack {
						row := ui.Row(c.Key(fmt.Sprintf("frame-%d-%d", f.ID, i))).Padding(4, 6).Gap(6).Radius(theme.RadiusRow)
						if f.Path == dbg.CurrentPath && f.Line == dbg.CurrentLine {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							ui.Text(c, f.Name).FontSize(11).Bold().TextColor(p.Text).Grow(1)
							if f.RelPath != "" {
								ui.Textf(c, "%s:%d", filepath.Base(f.RelPath), f.Line).FontSize(11).TextColor(p.TextMuted)
							}
						})
						row.ContextMenu(func(m *ui.Menu) {
							fr := f
							if m.Item("跳转到此栈帧源码").Disabled(fr.Path == "").Chosen() {
								a.pushHistory()
								a.navigateTo(fr.Path, fr.Line, 1)
							}
							if m.Item("复制函数名").Chosen() {
								c.WriteClipboard(fr.Name)
								a.statusMsg = "已复制 " + fr.Name
							}
							if m.Item("复制栈帧位置").Disabled(fr.RelPath == "").Chosen() {
								ref := fmt.Sprintf("%s:%d", fr.RelPath, fr.Line)
								c.WriteClipboard(ref)
								a.statusMsg = "已复制 " + ref
							}
						})
						if row.Clicked() {
							fr := f
							frameID := fr.ID
							a.selectedFrameID = frameID
							a.resetDebugVarCache(false)
							a.clearDebugVarEdit()
							if fr.Path != "" && fr.Line > 0 {
								a.pushHistory()
								a.navigateTo(fr.Path, fr.Line, 1)
							}
							if eng := a.eng; eng != nil {
								go func() {
									ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
									defer cancel()
									_, _ = eng.DebugSelectFrame(ctx, frameID)
								}()
							}
						}
					}
				})
			})
		})

		// Right Column: Compact Evaluate bar + wide Local Variables & Return Values
		ui.Column(c).Grow(1).MinWidth(0).Children(func() {
			ui.Row(c).Height(30).Padding(0, 8).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				evInp := ui.TextInput(c.Key("dbg-eval-input"), &a.evalInput).Grow(1).Placeholder(a.tr("输入 Go 表达式求值 (Enter)...", "Evaluate Go expression (Enter)..."))
				if (wincPillBtn(c, p, "dbg-eval-btn", a.tr("求值", "Eval"), true) || evInp.Submitted()) && strings.TrimSpace(a.evalInput) != "" {
					expr := strings.TrimSpace(a.evalInput)
					a.evalInput = ""
					a.runDebugEval(expr)
				}
				if len(a.evalHistory) > 0 || a.evalOutput != "" {
					if wincPillBtn(c, p, "dbg-eval-clear", a.tr("清空求值", "Clear Eval"), false) {
						a.evalHistory = nil
						a.evalOutput = ""
					}
				}
			})

			if len(a.evalHistory) > 0 || a.evalOutput != "" {
				ui.Scroll(c.Key("dbg-eval-scroll")).MaxHeight(92).FillWidth().
					Background(p.CardBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					ui.Column(c).Padding(4, 10).Gap(2).FillWidth().Children(func() {
						for i, item := range a.evalHistory {
							evItem := item
							evRow := ui.Row(c.Key(fmt.Sprintf("evh-%d", i))).Gap(6).Padding(1, 4).Radius(theme.RadiusRow).AlignItems(ui.Center)
							if evRow.Hovered() {
								evRow.Background(p.Hover)
							}
							evRow.Children(func() {
								ui.Text(c, "> "+evItem.Expr).FontSize(11).Bold().TextColor(p.Accent).Shrink(0)
								outCol := p.GitAdd
								if evItem.IsErr {
									outCol = p.Error
								}
								ui.Text(c, "=> "+evItem.Output).FontSize(11).TextColor(outCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								if evRow.Hovered() {
									if wincIconBtn(c, p, fmt.Sprintf("evh-view-%d", i), theme.IconMax, 18, false, false, a.tr("查看完整结果", "View Full Result")) {
										a.openDebugEvalInspector(evItem.Expr, evItem.Output)
									}
									if wincIconBtn(c, p, fmt.Sprintf("evh-copy-%d", i), theme.IconCopy, 18, false, false, a.tr("复制结果", "Copy Result")) {
										c.WriteClipboard(evItem.Output)
										a.notifyToast(a.tr("已复制求值结果", "Copied Eval Result"), evItem.Expr, "info")
									}
								}
							})
							evRow.ContextMenu(func(m *ui.Menu) {
								if m.Item(a.tr("查看完整结果", "View Full Result")).Chosen() {
									a.openDebugEvalInspector(evItem.Expr, evItem.Output)
								}
								if m.Item(a.tr("复制结果", "Copy Result")).Chosen() {
									c.WriteClipboard(evItem.Output)
									a.notifyToast(a.tr("已复制求值结果", "Copied Eval Result"), evItem.Expr, "info")
								}
							})
						}
						if a.evalOutput != "" && len(a.evalHistory) == 0 {
							ui.Text(c, a.evalOutput).FontSize(11).TextColor(p.GitAdd)
						}
					})
				})
			}

			// Shared recursive variable tree renderer used by both Variables and expanded Watch children.
			var drawVar func(v dap.Variable, depth int, keyPrefix, varPath string)
			drawVar = func(v dap.Variable, depth int, keyPrefix, varPath string) {
				curVar := v
				isRet := strings.HasPrefix(curVar.Name, "~r")
				canSetVal := curVar.ParentRef > 0 && !isRet
				editingVar := a.dbgEditVarKey == keyPrefix
				expandable := curVar.Ref > 0
				expanded := expandable && a.isDebugVarExpanded(varPath, curVar.Ref)
				indent := float32(4 + depth*14)
				row := ui.Row(c.Key(keyPrefix)).Padding(2, 4, 2, indent).Gap(6).AlignItems(ui.Center).Radius(theme.RadiusRow)
				if row.Hovered() {
					row.Background(p.Hover)
				}
				actionClicked := false
				row.Children(func() {
					if expandable {
						chev := theme.IconChevR
						if expanded {
							chev = theme.IconChevD
						}
						theme.DrawIcon(c, chev, 9, p.TextDim)
					} else {
						ui.Box(c).Width(9)
					}
					nameCol := p.Accent
					if isRet {
						nameCol = p.Success
						ui.Text(c, "↩").FontSize(10.5).Bold().TextColor(p.Success)
					}
					ui.Text(c, curVar.Name).FontSize(11).Bold().TextColor(nameCol).Shrink(0)
					if editingVar {
						editInp := ui.TextInput(c.Key(keyPrefix+"-edit-val"), &a.dbgEditVarInput).
							Grow(1).MinWidth(70).Height(22).
							Placeholder(a.tr("输入新值 (Enter)...", "New value (Enter)...")).
							OnTextKey(func(k ui.TextKey) bool {
								if k.Key == ui.KeyEscape && k.Mods == 0 {
									a.clearDebugVarEdit()
									return true
								}
								return false
							})
						if a.dbgEditVarFocusPending {
							editInp.Focus()
							a.dbgEditVarFocusPending = false
						}
						okClicked := wincIconBtn(c, p, keyPrefix+"-edit-ok", theme.IconCheck, 18, false, false, a.tr("确认修改值", "Confirm Set Value"))
						cancelClicked := wincIconBtn(c, p, keyPrefix+"-edit-cancel", theme.IconClose, 18, false, false, a.tr("取消修改值", "Cancel Set Value"))
						if cancelClicked || editInp.Shortcut(0, ui.KeyEscape) {
							actionClicked = true
							a.clearDebugVarEdit()
						} else if okClicked || editInp.Submitted() {
							actionClicked = true
							parentRef := a.dbgEditVarParentRef
							varName := a.dbgEditVarName
							newVal := a.dbgEditVarInput
							a.clearDebugVarEdit()
							a.submitDebugSetVariable(parentRef, varName, newVal)
						}
					} else {
						ui.Text(c, curVar.Value).FontSize(11).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if row.Hovered() {
							if wincIconBtn(c, p, keyPrefix+"-view", theme.IconMax, 18, false, false, a.tr("查看完整值", "View Full Value")) {
								actionClicked = true
								a.openDebugVarInspector(curVar)
							}
							if wincIconBtn(c, p, keyPrefix+"-copy", theme.IconCopy, 18, false, false, a.tr("复制值", "Copy Value")) {
								actionClicked = true
								a.copyDebugVarValue(c, curVar, false)
							}
						}
					}
					if curVar.Type != "" {
						ui.Text(c, curVar.Type).FontSize(10).TextColor(p.TextDim).Shrink(0)
					}
				})
				row.ContextMenu(func(m *ui.Menu) {
					if m.Item(a.tr("查看完整值", "View Full Value")).Chosen() {
						a.openDebugVarInspector(curVar)
					}
					if m.Item(a.tr("复制值", "Copy Value")).Chosen() {
						a.copyDebugVarValue(c, curVar, false)
					}
					if _, uErr := strconv.Unquote(curVar.Value); uErr == nil || strings.HasPrefix(strings.TrimSpace(curVar.Value), `"`) {
						if m.Item(a.tr("复制纯文本值", "Copy Unquoted Text")).Chosen() {
							a.copyDebugVarValue(c, curVar, true)
						}
					}
					m.Separator()
					expr := strings.TrimSpace(curVar.EvaluateName)
					if expr == "" {
						expr = curVar.Name
					}
					if m.Item(a.tr("加入 Watch", "Add to Watch")).Disabled(strings.TrimSpace(expr) == "").Chosen() {
						a.dbgWatchCollapsed = false
						a.addDebugWatch(expr)
						a.notifyToast(a.tr("已加入 Watch", "Added to Watch"), expr, "info")
					}
					if m.Item(a.tr("修改值 (Set Value)", "Set Value")).Disabled(!canSetVal).Chosen() {
						a.dbgEditVarKey = keyPrefix
						a.dbgEditVarParentRef = curVar.ParentRef
						a.dbgEditVarName = curVar.Name
						a.dbgEditVarInput = curVar.Value
						a.dbgEditVarFocusPending = true
					}
					m.Separator()
					if m.Item(a.tr("复制表达式", "Copy Expression")).Chosen() {
						c.WriteClipboard(expr)
						a.notifyToast(a.tr("已复制表达式", "Copied Expression"), expr, "info")
					}
					if m.Item(a.tr("复制 Name = Value", "Copy Name = Value")).Chosen() {
						c.WriteClipboard(curVar.Name + " = " + curVar.Value)
						a.notifyToast(a.tr("已复制", "Copied"), curVar.Name, "info")
					}
				})
				if !editingVar && !actionClicked && row.Clicked() {
					if expandable {
						a.toggleExpandDebugVar(varPath, curVar.Ref)
					} else {
						a.openDebugVarInspector(curVar)
					}
				}
				if expanded && depth < 10 {
					children, loaded := a.varChildren[curVar.Ref]
					if !loaded {
						ui.Text(c, "…").FontSize(10.5).TextColor(p.TextDim).Padding(1, 4, 1, indent+16)
					} else if len(children) == 0 {
						ui.Text(c, a.tr("(空)", "(empty)")).FontSize(10.5).TextColor(p.TextDim).Padding(1, 4, 1, indent+16)
					} else {
						childPaths := siblingVarPaths(varPath, children)
						for ci, ch := range children {
							drawVar(ch, depth+1, fmt.Sprintf("%s.%d", keyPrefix, ci), childPaths[ci])
						}
					}
				}
			}

			// Collapsible Watch section (directly above Variables & Return Values)
			var watchExprs []string
			if a.eng != nil {
				watchExprs, _ = a.eng.DebugWatches(context.Background())
			}
			if a.dbgWatchEditActive && (a.dbgWatchEditIdx < 0 || a.dbgWatchEditIdx >= len(watchExprs)) {
				a.dbgWatchEditActive = false
				a.dbgWatchEditInput = ""
			}
			watchByName := make(map[string]dap.Variable, len(dbg.Watches))
			for _, wv := range dbg.Watches {
				if _, exists := watchByName[wv.Name]; !exists {
					watchByName[wv.Name] = wv
				}
			}
			resolveWatchVar := func(idx int, expr string) dap.Variable {
				if idx >= 0 && idx < len(dbg.Watches) && dbg.Watches[idx].Name == expr {
					v := dbg.Watches[idx]
					if v.EvaluateName == "" {
						v.EvaluateName = expr
					}
					return v
				}
				if v, ok := watchByName[expr]; ok {
					if v.EvaluateName == "" {
						v.EvaluateName = expr
					}
					return v
				}
				return dap.Variable{
					Name:         expr,
					EvaluateName: expr,
				}
			}

			ui.Row(c.Key("dbg-watch-header")).Height(28).Padding(0, 8).Gap(6).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				toggle := ui.Row(c.Key("dbg-watch-toggle")).Gap(4).AlignItems(ui.Center).
					Cursor(ui.CursorPointer).Shrink(0)
				toggle.Children(func() {
					chev := theme.IconChevD
					if a.dbgWatchCollapsed {
						chev = theme.IconChevR
					}
					theme.DrawIcon(c, chev, 9.5, p.TextDim)
					ui.Textf(c, "Watch (%d)", len(watchExprs)).FontSize(11).Bold().TextColor(p.TextMuted)
				})
				if toggle.Clicked() {
					a.dbgWatchCollapsed = !a.dbgWatchCollapsed
				}
				watchInp := ui.TextInput(c.Key("dbg-watch-add-input"), &a.dbgWatchAddInput).
					Grow(1).MinWidth(80).Height(22).
					Placeholder(a.tr("添加 Watch 表达式 (Enter)...", "Add Watch expression (Enter)..."))
				addClicked := wincIconBtn(c, p, "dbg-watch-add-btn", theme.IconPlus, 20, false, strings.TrimSpace(a.dbgWatchAddInput) == "", a.tr("添加 Watch 表达式", "Add Watch Expression"))
				if (addClicked || watchInp.Submitted()) && strings.TrimSpace(a.dbgWatchAddInput) != "" {
					expr := strings.TrimSpace(a.dbgWatchAddInput)
					a.dbgWatchAddInput = ""
					a.dbgWatchCollapsed = false
					a.addDebugWatch(expr)
				}
			})

			if !a.dbgWatchCollapsed && len(watchExprs) > 0 {
				ui.Scroll(c.Key("dbg-watch-scroll")).MaxHeight(140).FillWidth().
					Background(p.CardBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					ui.Column(c).Padding(4, 8).Gap(2).FillWidth().Children(func() {
						for wi, rawExpr := range watchExprs {
							wIdx := wi
							wExpr := rawExpr
							wKey := fmt.Sprintf("watch-%d-%s", wIdx, wExpr)
							if a.dbgWatchEditActive && a.dbgWatchEditIdx == wIdx {
								ui.Row(c.Key(wKey+"-edit-row")).Padding(2, 4).Gap(4).AlignItems(ui.Center).FillWidth().Children(func() {
									editInp := ui.TextInput(c.Key(fmt.Sprintf("dbg-watch-edit-input-%d", wIdx)), &a.dbgWatchEditInput).
										AutoFocus().Grow(1).MinWidth(80).Height(22).
										Placeholder(a.tr("编辑 Watch 表达式...", "Edit Watch expression...")).
										OnTextKey(func(k ui.TextKey) bool {
											if k.Key == ui.KeyEscape && k.Mods == 0 {
												a.dbgWatchEditActive = false
												a.dbgWatchEditInput = ""
												return true
											}
											return false
										})
									okClicked := wincIconBtn(c, p, wKey+"-edit-ok", theme.IconCheck, 18, false, strings.TrimSpace(a.dbgWatchEditInput) == "", a.tr("保存 Watch 表达式", "Save Watch Expression"))
									cancelClicked := wincIconBtn(c, p, wKey+"-edit-cancel", theme.IconClose, 18, false, false, a.tr("取消编辑 Watch", "Cancel Watch Edit"))
									if cancelClicked || editInp.Shortcut(0, ui.KeyEscape) {
										a.dbgWatchEditActive = false
										a.dbgWatchEditInput = ""
									} else if (okClicked || editInp.Submitted()) && strings.TrimSpace(a.dbgWatchEditInput) != "" {
										nextExpr := strings.TrimSpace(a.dbgWatchEditInput)
										a.dbgWatchEditActive = false
										a.dbgWatchEditInput = ""
										a.updateDebugWatch(wIdx, nextExpr)
									}
								})
								continue
							}

							wVar := resolveWatchVar(wIdx, wExpr)
							wVarPath := "watch:" + escapeVarPathSeg(wExpr)
							expandable := wVar.Ref > 0
							expanded := expandable && a.isDebugVarExpanded(wVarPath, wVar.Ref)
							row := ui.Row(c.Key(wKey)).Padding(2, 4, 2, 4).Gap(6).AlignItems(ui.Center).Radius(theme.RadiusRow)
							if row.Hovered() {
								row.Background(p.Hover)
							}
							actionClicked := false
							row.Children(func() {
								if expandable {
									chev := theme.IconChevR
									if expanded {
										chev = theme.IconChevD
									}
									theme.DrawIcon(c, chev, 9, p.TextDim)
								} else {
									ui.Box(c).Width(9)
								}
								ui.Text(c, wExpr).FontSize(11).Bold().TextColor(p.Accent).Shrink(0)
								valText := wVar.Value
								valCol := p.Text
								if wVar.Type == "error" || strings.HasPrefix(valText, "<error:") {
									valCol = p.Error
								} else if valText == "" {
									valText = a.tr("(暂停时求值)", "(not evaluated)")
									valCol = p.TextDim
								}
								ui.Text(c, valText).FontSize(11).TextColor(valCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								if row.Hovered() {
									if wincIconBtn(c, p, wKey+"-edit", theme.IconCode, 18, false, false, a.tr("编辑表达式 (Edit)", "Edit Expression")) {
										actionClicked = true
										a.dbgWatchEditActive = true
										a.dbgWatchEditIdx = wIdx
										a.dbgWatchEditInput = wExpr
									}
									if wincIconBtn(c, p, wKey+"-view", theme.IconMax, 18, false, false, a.tr("查看完整值", "View Full Value")) {
										actionClicked = true
										a.openDebugVarInspector(wVar)
									}
									if wincIconBtn(c, p, wKey+"-copy", theme.IconCopy, 18, false, false, a.tr("复制值", "Copy Value")) {
										actionClicked = true
										a.copyDebugVarValue(c, wVar, false)
									}
									if wincIconBtn(c, p, wKey+"-rm", theme.IconClose, 18, false, false, a.tr("移除 Watch", "Remove Watch")) {
										actionClicked = true
										a.dbgWatchEditActive = false
										a.dbgWatchEditInput = ""
										a.removeDebugWatch(wIdx)
									}
								}
								if wVar.Type != "" && wVar.Type != "error" {
									ui.Text(c, wVar.Type).FontSize(10).TextColor(p.TextDim).Shrink(0)
								}
							})
							row.ContextMenu(func(m *ui.Menu) {
								if m.Item(a.tr("编辑表达式 (Edit)", "Edit Expression")).Chosen() {
									a.dbgWatchEditActive = true
									a.dbgWatchEditIdx = wIdx
									a.dbgWatchEditInput = wExpr
								}
								if m.Item(a.tr("查看完整值", "View Full Value")).Chosen() {
									a.openDebugVarInspector(wVar)
								}
								if m.Item(a.tr("复制值", "Copy Value")).Chosen() {
									a.copyDebugVarValue(c, wVar, false)
								}
								m.Separator()
								if m.Item(a.tr("移除 Watch", "Remove Watch")).Chosen() {
									a.dbgWatchEditActive = false
									a.dbgWatchEditInput = ""
									a.removeDebugWatch(wIdx)
								}
							})
							if !actionClicked && row.DoubleClicked() {
								a.openDebugVarInspector(wVar)
							} else if !actionClicked && row.Clicked() {
								if expandable {
									a.toggleExpandDebugVar(wVarPath, wVar.Ref)
								}
							}
							if expanded {
								children, loaded := a.varChildren[wVar.Ref]
								if !loaded {
									ui.Text(c, "…").FontSize(10.5).TextColor(p.TextDim).Padding(1, 4, 1, 20)
								} else if len(children) == 0 {
									ui.Text(c, a.tr("(空)", "(empty)")).FontSize(10.5).TextColor(p.TextDim).Padding(1, 4, 1, 20)
								} else {
									childPaths := siblingVarPaths(wVarPath, children)
									for ci, ch := range children {
										drawVar(ch, 1, fmt.Sprintf("%s.%d", wKey, ci), childPaths[ci])
									}
								}
							}
						}
					})
				})
			}

			ui.Row(c).Height(26).Padding(0, 10).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, "Variables & Return Values (%d)", len(dbg.Variables)).FontSize(11).Bold().TextColor(p.TextMuted)
			})
			ui.Scroll(c).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(4, 8).Gap(2).Children(func() {
					if len(dbg.Variables) == 0 {
						ui.Text(c, a.tr("当前无局部变量（停在断点后显示）", "No local variables (available when paused)")).
							FontSize(11).TextColor(p.TextDim).Padding(8, 6)
						return
					}
					varScopePrefix := "var:" + escapeVarPathSeg(activeDebugFrameName(dbg, a.selectedFrameID))
					rootPaths := siblingVarPaths(varScopePrefix, dbg.Variables)
					for i, v := range dbg.Variables {
						drawVar(v, 0, fmt.Sprintf("var-%d-%s", i, v.Name), rootPaths[i])
					}
				})
			})
		})
	})
}

func (a *App) debugToolbarView(c *ui.Context, p theme.Palette, dbg *dap.Snapshot, state string) {
	ui.Row(c.Key("dbg-toolbar")).Height(32).FillWidth().Padding(0, 10).Gap(6).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		// Status dot / spinner
		switch state {
		case "starting":
			loading.Arc(c, loading.Options{Size: 12, Color: p.Accent})
			ui.Text(c, a.tr("正在编译并启动 Delve...", "Building & Starting Delve...")).FontSize(11).Bold().TextColor(p.Accent)
		case "running":
			loading.Arc(c, loading.Options{Size: 12, Color: p.Success})
			ui.Text(c, a.tr("运行中", "Running")).FontSize(11).Bold().TextColor(p.Success)
		case "paused":
			ui.Box(c).Width(8).Height(8).Radius(4).Background(p.Warning)
			lbl := a.tr("已暂停", "Paused")
			if dbg != nil && dbg.StopReason != "" {
				lbl += " (" + dbg.StopReason + ")"
			}
			ui.Text(c, lbl).FontSize(11).Bold().TextColor(p.Warning)
		case "error":
			ui.Box(c).Width(8).Height(8).Radius(4).Background(p.Error)
			ui.Text(c, a.tr("启动失败", "Launch Failed")).FontSize(11).Bold().TextColor(p.Error)
		case "exited":
			ui.Box(c).Width(8).Height(8).Radius(4).Background(p.TextDim)
			ui.Text(c, a.tr("已退出", "Exited")).FontSize(11).Bold().TextColor(p.TextMuted)
		default:
			ui.Box(c).Width(8).Height(8).Radius(4).Background(p.Success)
			ui.Text(c, a.tr("Delve 就绪", "Delve Ready")).FontSize(11).Bold().TextColor(p.Text)
		}

		if dbg != nil && (dbg.Program != "" || dbg.Mode != "") && state != "idle" {
			target := dbg.Program
			if dbg.Mode != "" {
				if target != "" {
					target = dbg.Mode + " · " + target
				} else {
					target = dbg.Mode
				}
			}
			ui.Text(c, target).FontSize(11).TextColor(p.TextMuted).MaxWidth(160).SingleLine().Ellipsis("…")
		}

		// IDEA/GoLand-style sub-tabs: Debugger | Console + Split toggle (active/paused/exited)
		if state == "running" || state == "paused" || state == "exited" {
			ui.Box(c).Width(1).Height(14).Background(p.Border).Shrink(0)
			if a.debugSubTabPill(c, p, "dbg-sub-debugger", a.tr("调试器", "Debugger"), !a.debugSubTabSplit && a.debugSubTab == "debugger", 0, a.tr("调用栈、Goroutines、变量与表达式求值", "Call stack, goroutines, variables & evaluate")) {
				a.debugSubTab = "debugger"
				a.debugSubTabSplit = false
				a.debugSubTabManual = true
			}
			unread := a.debugConsoleUnreadCount(dbg)
			if a.debugSubTabPill(c, p, "dbg-sub-console", a.tr("控制台", "Console"), !a.debugSubTabSplit && a.debugSubTab == "console", unread, a.tr("全宽程序输出日志（支持搜索、ANSI 颜色与堆栈跳转）", "Full-width program console output (filter, ANSI colors & stack links)")) {
				a.debugSubTab = "console"
				a.debugSubTabSplit = false
				a.debugSubTabManual = true
				if a.debugConsoleFollow {
					a.debugConsolePinBottom = true
				}
				if dbg != nil {
					a.debugConsoleSeenCount = len(dbg.Output)
				}
			}
			if a.debugSubTabPill(c, p, "dbg-sub-split", a.tr("并排", "Split"), a.debugSubTabSplit, 0, a.tr("宽屏并排显示调试器与控制台", "Show Debugger and Console side-by-side")) {
				a.debugSubTabSplit = !a.debugSubTabSplit
				if a.debugSubTabSplit {
					if a.debugConsoleFollow {
						a.debugConsolePinBottom = true
					}
					if dbg != nil {
						a.debugConsoleSeenCount = len(dbg.Output)
					}
				}
			}
		}

		ui.Box(c).Grow(1)

		// View All Breakpoints button (GoLand ⇧⌘F8)
		bps, _ := a.eng.ListBreakpoints(context.Background())
		bpLbl := a.tr("断点", "Breakpoints")
		if len(bps) > 0 {
			bpLbl = fmt.Sprintf("%s (%d)", bpLbl, len(bps))
		}
		if wincPillBtn(c, p, "dbg-tb-bps", bpLbl, false) {
			a.openBreakpointsModal()
		}

		// Quick Mute All Breakpoints toggle pill
		muted := a.eng != nil && a.eng.BreakpointsMuted()
		muteTip := a.tr("静音全部断点（调试时临时跳过所有断点）", "Mute all breakpoints temporarily")
		if muted {
			muteTip = a.tr("断点已全局静音（点击取消静音）", "All breakpoints are muted (click to unmute)")
		}
		muteBtn := ui.Row(c.Key("dbg-tb-mute-bps")).Height(24).Padding(0, 8).Gap(5).Center().
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
			Label(a.tr("静音断点", "Mute BPs")).Tooltip(muteTip)
		if muted {
			muteBtn.Background(p.Warning.Alpha(0.20)).BorderWidth(1).BorderColor(p.Warning.Alpha(0.75))
			if muteBtn.Hovered() {
				muteBtn.Background(p.Warning.Alpha(0.28))
			}
		} else {
			muteBtn.Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
			if muteBtn.Hovered() {
				muteBtn.Background(p.CurrentFile)
			}
		}
		muteBtn.Children(func() {
			if muted {
				ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(p.Warning)
				ui.Text(c, a.tr("静音断点", "Mute BPs")).FontSize(11).Bold().TextColor(p.Warning)
			} else {
				ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(ui.Transparent).
					BorderWidth(1.2).BorderColor(p.TextMuted)
				ui.Text(c, a.tr("静音断点", "Mute BPs")).FontSize(11).TextColor(p.TextMuted)
			}
		})
		if muteBtn.Clicked() {
			a.toggleBreakpointsMuted()
		}

		// Compact "运行时协程" (Show/Hide Go runtime/system goroutines) toggle pill
		sysTip := a.tr("默认隐藏 Go 运行时协程（点击显示并用于下次启动）", "Runtime goroutines hidden by default (click to show)")
		if a.dbgShowSystemGoroutines {
			sysTip = a.tr("正在显示 Go 运行时协程（点击隐藏并用于下次启动）", "Showing runtime goroutines (click to hide)")
		}
		sysBtn := ui.Row(c.Key("dbg-tb-sys-gor")).Height(24).Padding(0, 8).Gap(5).Center().
			Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
			Label(a.tr("运行时协程", "Runtime Gs")).Tooltip(sysTip)
		if a.dbgShowSystemGoroutines {
			sysBtn.Background(p.Accent.Alpha(0.18)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.75))
			if sysBtn.Hovered() {
				sysBtn.Background(p.Accent.Alpha(0.26))
			}
		} else {
			sysBtn.Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
			if sysBtn.Hovered() {
				sysBtn.Background(p.CurrentFile)
			}
		}
		sysBtn.Children(func() {
			if a.dbgShowSystemGoroutines {
				ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(p.Accent)
				ui.Text(c, a.tr("运行时协程", "Runtime Gs")).FontSize(11).Bold().TextColor(p.Accent)
			} else {
				ui.Box(c).Width(7).Height(7).Radius(3.5).Shrink(0).Background(ui.Transparent).
					BorderWidth(1.2).BorderColor(p.TextMuted)
				ui.Text(c, a.tr("运行时协程", "Runtime Gs")).FontSize(11).TextColor(p.TextMuted)
			}
		})
		if sysBtn.Clicked() {
			a.dbgShowSystemGoroutines = !a.dbgShowSystemGoroutines
		}

		// Active debug session Goroutine Dump export button
		if state == "paused" || state == "running" {
			if wincPillBtn(c, p, "dbg-tb-dump", a.tr("导出 Dump", "Goroutine Dump"), false) {
				a.openGoroutineDump()
			}
		}

		switch state {
		case "starting":
			if wincDangerBtn(c, p, "dbg-tb-cancel", a.tr("取消启动", "Cancel")) {
				a.controlDebug("stop")
			}
		case "paused":
			if wincColoredIconBtn(c, p, "dbg-tb-cont", theme.IconPlay, 22, p.Success, a.withShortcutHint(a.tr("继续", "Continue"), keymap.ActionResume)) {
				a.controlDebug("continue")
			}
			if wincColoredIconBtn(c, p, "dbg-tb-over", theme.IconStepOvr, 22, p.Warning, a.withShortcutHint(a.tr("步过", "Step Over"), keymap.ActionStepOver)) {
				a.controlDebug("step_over")
			}
			if wincIconBtn(c, p, "dbg-tb-in", theme.IconStepIn, 22, false, false, a.withShortcutHint(a.tr("步入", "Step In"), keymap.ActionStepInto)) {
				a.controlDebug("step_in")
			}
			if wincColoredIconBtn(c, p, "dbg-tb-smart", theme.IconSmartStep, 22, p.AIViolet, a.withShortcutHint(a.tr("智能步入", "Smart Step Into"), keymap.ActionSmartStepInto)) {
				a.triggerSmartStepInto()
			}
			if wincPillBtn(c, p, "dbg-tb-out", a.tr("步出", "Step Out"), false) {
				a.controlDebug("step_out")
			}
			if a.lastDebugCfg != nil {
				if wincPillBtn(c, p, "dbg-tb-rerun-p", a.tr("重启", "Rerun"), false) {
					cfgCopy := *a.lastDebugCfg
					a.launchDebugConfig(a.lastDebugLabel, cfgCopy)
				}
			}
			if wincDangerBtn(c, p, "dbg-tb-stop-p", a.tr("停止", "Stop")) {
				a.controlDebug("stop")
			}
		case "running":
			if wincPillBtn(c, p, "dbg-tb-pause", a.tr("暂停", "Pause"), false) {
				a.controlDebug("pause")
			}
			if a.lastDebugCfg != nil {
				if wincPillBtn(c, p, "dbg-tb-rerun-r", a.tr("重启", "Rerun"), false) {
					cfgCopy := *a.lastDebugCfg
					a.launchDebugConfig(a.lastDebugLabel, cfgCopy)
				}
			}
			if wincDangerBtn(c, p, "dbg-tb-stop-r", a.tr("停止", "Stop")) {
				a.controlDebug("stop")
			}
		case "exited", "error":
			if a.lastDebugCfg != nil {
				if wincPillBtn(c, p, "dbg-tb-retry", a.tr("重新调试", "Rerun"), true) {
					cfgCopy := *a.lastDebugCfg
					a.launchDebugConfig(a.lastDebugLabel, cfgCopy)
				}
			}
			if wincPillBtn(c, p, "dbg-tb-proc-ex", a.tr("选择进程", "Attach Process"), false) {
				a.openProcessPickerModal()
			}
			if wincPillBtn(c, p, "dbg-tb-remote-ex", a.tr("远端 Delve", "Remote Delve"), false) {
				a.openRemoteAttachModal()
			}
			if wincPillBtn(c, p, "dbg-tb-cfg", a.tr("运行配置…", "Run Configs…"), false) {
				a.openRunConfigModal(nil)
			}
			if wincPillBtn(c, p, "dbg-tb-home", a.tr("返回启动页", "Targets"), false) {
				a.eng.DebugClear()
			}
		default:
			if wincPillBtn(c, p, "dbg-tb-proc-idle", a.tr("选择进程", "Attach Process"), false) {
				a.openProcessPickerModal()
			}
			if wincPillBtn(c, p, "dbg-tb-remote-idle", a.tr("远端 Delve", "Remote Delve"), false) {
				a.openRemoteAttachModal()
			}
			if wincPillBtn(c, p, "dbg-tb-cfg-idle", a.tr("运行与调试配置…", "Run / Debug Configs…"), false) {
				a.openRunConfigModal(nil)
			}
		}
	})
}

func (a *App) debugIdleView(c *ui.Context, p theme.Palette) {
	mains := a.workspaceMainPackages()
	curPkg := a.currentPkgPattern()
	curHasTests := a.eng != nil && a.eng.PackageHasTests(curPkg)
	// Read the run picker's choice without mutating it (this view renders every frame).
	var activeRC *config.RunConfig
	if rc, ok := a.pickedRunConfig(); ok && isDelveDebuggable(rc) {
		activeRC = &rc
	}

	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).Grow(1).FillWidth().Padding(14, 18).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.tr("Delve 调试器已就绪（与 MCP 实时共享）", "Delve Debugger Ready (Shared with MCP)")).FontSize(13).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("点击行号设置断点，选择下方目标启动调试，或点击代码行旁绿色 ▶ 图标单独调试 main / Test。", "Click a line gutter to set breakpoints, pick a target below, or click the green ▶ icon beside main / Test.")).
				FontSize(11.5).TextColor(p.TextMuted)

			// Primary launch actions: Active RunConfig, discovered main packages, and current package test
			ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
				if activeRC != nil {
					rc := *activeRC
					if wincPillBtn(c, p, "dbg-active-rc", fmt.Sprintf("调试配置: %s", rc.Name), true) {
						a.debugRunConfig(rc)
					}
				}
				testLabel := fmt.Sprintf(a.tr("调试当前包测试 (%s)", "Debug Package Tests (%s)"), curPkg)
				if !curHasTests {
					testLabel = fmt.Sprintf(a.tr("调试当前包测试 (%s · 无测试文件)", "Debug Package Tests (%s · no tests)"), curPkg)
				}
				if wincPillBtn(c, p, "dbg-pkg-test", testLabel, activeRC == nil && curHasTests) {
					a.launchDebugCurrentPkg("test")
				}
				if len(mains) == 0 {
					if wincPillBtn(c, p, "dbg-pkg-main", a.tr("调试工作区主程序 (debug)", "Debug Workspace Main (debug)"), false) {
						a.launchDebugCurrentPkg("debug")
					}
				} else {
					limit := len(mains)
					if limit > 6 {
						limit = 6
					}
					for i := 0; i < limit; i++ {
						mp := mains[i]
						isPrimary := activeRC == nil && !curHasTests && i == 0
						if wincPillBtn(c, p, fmt.Sprintf("dbg-main-%d", i), fmt.Sprintf(a.tr("调试主程序 %s", "Debug %s"), mp), isPrimary) {
							if rc := a.findMatchingRunConfig(mp, "debug"); rc != nil {
								a.debugRunConfig(*rc)
							} else {
								a.launchDebugPackage("debug", mp)
							}
						}
					}
				}
			})

			ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Padding(2, 0, 0, 0).Children(func() {
				if wincPillBtn(c, p, "dbg-idle-pick-proc", a.tr("选择进程", "Attach Process"), false) {
					a.openProcessPickerModal()
				}
				if wincPillBtn(c, p, "dbg-idle-remote", a.tr("远端 Delve", "Remote Delve"), false) {
					a.openRemoteAttachModal()
				}
				wincSep(c, p)
				pidInp := ui.TextInput(c.Key("dbg-idle-pid-input"), &a.attachPIDInput).Width(130).Placeholder("Attach PID...")
				if (wincPillBtn(c, p, "dbg-attach-pid", a.tr("Attach 进程", "Attach PID"), false) || pidInp.Submitted()) && strings.TrimSpace(a.attachPIDInput) != "" {
					if pid, err := strconv.Atoi(strings.TrimSpace(a.attachPIDInput)); err == nil && pid > 0 {
						a.attachDebugPID(pid)
					} else {
						a.notifyToast(a.tr("无效 PID", "Invalid PID"), a.tr("请输入有效的数字进程 ID", "Please enter a valid numeric process ID"), "warning")
					}
				}
			})
		})
	})
}

func (a *App) debugStartingView(c *ui.Context, p theme.Palette, dbg *dap.Snapshot) {
	ui.Column(c).Grow(1).FillWidth().Padding(14, 16).Gap(10).Children(func() {
		ui.Row(c).Gap(10).AlignItems(ui.Center).Padding(10, 12).Radius(theme.RadiusRow).
			Background(p.Accent.Alpha(0.08)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.25)).Children(func() {
			loading.Arc(c, loading.Options{Size: 16, Color: p.Accent})
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				title := a.tr("正在编译并启动 Delve 调试器...", "Building & launching Delve debugger...")
				if dbg != nil && dbg.Mode == "remote" {
					title = a.tr("正在连接远端 Delve 调试器...", "Connecting to remote Delve...")
				} else if dbg != nil && dbg.Mode == "attach" {
					title = a.tr("正在附加 Delve 到本地进程...", "Attaching Delve to local process...")
				} else if dbg != nil && dbg.Program != "" {
					title = fmt.Sprintf(a.tr("正在编译并启动 %s (%s)...", "Building & launching %s (%s)..."), dbg.Program, dbg.Mode)
				}
				ui.Text(c, title).FontSize(12).Bold().TextColor(p.Text)
				ui.Text(c, a.tr("大型 Go 仓库首次带调试符号编译 (-gcflags=\"all=-N -l\") 可能需要 10~40 秒，请稍候。",
					"First unoptimized build (-gcflags=\"all=-N -l\") on large Go repos may take 10-40s.")).
					FontSize(11).TextColor(p.TextMuted)
			})
		})
		if dbg != nil && len(dbg.Output) > 0 {
			ui.Scroll(c).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(4, 6).Gap(2).FillWidth().Children(func() {
					for i, line := range dbg.Output {
						a.debugOutputLine(c, p, fmt.Sprintf("dstart-%d", i), line)
					}
				})
			})
		}
	})
}

func (a *App) debugErrorView(c *ui.Context, p theme.Palette, dbg *dap.Snapshot) {
	errHeadline := a.tr("未知调试启动错误", "Unknown debug launch error")
	if dbg != nil && strings.TrimSpace(dbg.Error) != "" {
		errHeadline = dbg.Error
	}
	ui.Column(c).Grow(1).FillWidth().Padding(12, 14).Gap(8).Children(func() {
		ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(theme.RadiusRow).
			Background(p.Error.Alpha(0.10)).BorderWidth(1).BorderColor(p.Error.Alpha(0.32)).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				theme.DrawIcon(c, theme.IconAlert, 13, p.Error)
				ui.Text(c, a.tr("Delve 调试启动失败", "Delve Debug Launch Failed")).FontSize(12).Bold().TextColor(p.Error).Grow(1)
				if wincPillBtn(c, p, "dbg-err-copy", a.tr("复制错误", "Copy Error"), false) {
					full := errHeadline
					if dbg != nil && len(dbg.Output) > 0 {
						full = strings.Join(dbg.Output, "\n")
					}
					c.WriteClipboard(full)
					a.notifyToast(a.tr("已复制调试错误", "Debug Error Copied"), "", "info")
				}
			})
			ui.Text(c, errHeadline).FontSize(11.5).TextColor(p.Text)
		})

		if dbg != nil && len(dbg.Output) > 0 {
			ui.Scroll(c).Grow(1).FillWidth().BorderWidth(1).BorderColor(p.Border).Radius(theme.RadiusRow).
				Background(p.GroupBg).Children(func() {
				ui.Column(c).Padding(8, 10).Gap(2).FillWidth().Children(func() {
					for i, line := range dbg.Output {
						a.debugOutputLine(c, p, fmt.Sprintf("derr-%d", i), line)
					}
				})
			})
		}
	})
}

func (a *App) debugOutputLine(c *ui.Context, p theme.Palette, key, line string) {
	a.debugOutputLineRow(c, p, key, line, true, 0)
}

func (a *App) problemsPanelView(c *ui.Context, p theme.Palette, diags []engineDiagnostic) {
	if len(diags) == 0 {
		ui.Column(c).Grow(1).Center().Children(func() {
			ui.Text(c, "工作区无诊断问题 ✓").FontSize(12).TextColor(p.TextMuted)
		})
		return
	}
	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).Padding(4, 8).Gap(2).Children(func() {
			for i, d := range diags {
				row := ui.Row(c.Key(i)).Padding(4, 8).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
				if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					sevColor := p.TextMuted
					switch d.Severity {
					case "error":
						sevColor = p.Error
					case "warning":
						sevColor = p.Warning
					}
					ui.Text(c, strings.ToUpper(d.Severity)).FontSize(10).Bold().TextColor(sevColor)
					ui.Textf(c, "%s:%d:%d", d.RelPath, d.Line, d.Col).FontSize(11).TextColor(p.TextMuted)
					ui.Text(c, d.Message).FontSize(12).TextColor(p.Text).Grow(1)
				})
				row.ContextMenu(func(m *ui.Menu) {
					diag := d
					if m.Item("跳转到问题位置").Chosen() {
						a.pushHistory()
						a.navigateTo(diag.Path, diag.Line, diag.Col)
					}
					if m.Item("快速修复 / 自动导包").Chosen() {
						a.pushHistory()
						a.navigateTo(diag.Path, diag.Line, diag.Col)
						if tab := a.currentTab(); tab != nil {
							a.openQuickFix(tab.doc, tab.editor.Cursor())
						}
					}
					m.Separator()
					if m.Item("复制诊断信息").Chosen() {
						c.WriteClipboard(diag.Message)
						a.statusMsg = "已复制诊断信息"
					}
					if m.Item("复制 文件:行号").Chosen() {
						ref := fmt.Sprintf("%s:%d", diag.RelPath, diag.Line)
						c.WriteClipboard(ref)
						a.statusMsg = "已复制 " + ref
					}
				})
				if row.Clicked() {
					a.pushHistory()
					a.navigateTo(d.Path, d.Line, d.Col)
				}
			}
		})
	})
}

func (a *App) openQuickOpen() {
	a.quickOpen = true
	a.quickQuery = ""
	a.quickSelIdx = 0
}

func (a *App) quickOpenModal(c *ui.Context, p theme.Palette) {
	wincFloatingCard(c, p, &a.quickOpen, 560, func() {
		ui.Column(c.Key("quick-open-card")).Height(400).FillWidth().Children(func() {
			var submitted bool
			ui.Row(c).Padding(10, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				sf := ui.SearchField(c.Key("quick-open-search"), &a.quickQuery).Grow(1).AutoFocus().
					Placeholder(a.tr("快速打开文件 (支持 文件名:行号)...", "Quick Open file (supports file:line)..."))
				if sf.Submitted() {
					submitted = true
				}
				if a.quickQuery != a.lastQuickQuery {
					a.lastQuickQuery = a.quickQuery
					a.quickSelIdx = 0
				}
				ui.Text(c, "ESC").FontSize(10).TextColor(p.TextDim)
			})

			rawQ := strings.TrimSpace(a.quickQuery)
			qPart := rawQ
			jumpLine := 0
			if colon := strings.LastIndexByte(rawQ, ':'); colon > 0 {
				var ln int
				if _, err := fmt.Sscanf(rawQ[colon+1:], "%d", &ln); err == nil && ln > 0 {
					qPart = rawQ[:colon]
					jumpLine = ln
				}
			}
			q := strings.ToLower(qPart)

			type quickMatch struct {
				rel   string
				abs   string
				score int
			}

			// Track open / MRU files so empty query and fuzzy ties prioritize active workflow files.
			openRank := make(map[string]int, len(a.tabMRU)+len(a.openOrder))
			for i, abs := range a.tabMRU {
				openRank[abs] = 2000 - i*10
			}
			for i, abs := range a.openOrder {
				if _, ok := openRank[abs]; !ok {
					openRank[abs] = 1000 - i*5
				}
			}

			scored := make([]quickMatch, 0, 64)
			seenAbs := make(map[string]bool, len(a.files))
			for _, f := range a.files {
				relSlash := filepath.ToSlash(f.RelPath)
				if q == "" {
					sc := openRank[f.AbsPath]
					if isHiddenDotPath(relSlash) {
						sc -= 500
					}
					scored = append(scored, quickMatch{rel: f.RelPath, abs: f.AbsPath, score: sc})
					seenAbs[f.AbsPath] = true
					continue
				}
				sc, ok := fuzzyScorePath(relSlash, q)
				if !ok {
					continue
				}
				sc += openRank[f.AbsPath] / 20
				scored = append(scored, quickMatch{rel: f.RelPath, abs: f.AbsPath, score: sc})
				seenAbs[f.AbsPath] = true
			}
			// Include open tabs even if outside the initial file walk snapshot.
			for _, abs := range a.tabMRU {
				if seenAbs[abs] {
					continue
				}
				t, ok := a.tabs[abs]
				if !ok || t.doc == nil {
					continue
				}
				relSlash := filepath.ToSlash(t.doc.RelPath)
				if q == "" {
					scored = append(scored, quickMatch{rel: t.doc.RelPath, abs: abs, score: openRank[abs]})
					continue
				}
				if sc, ok := fuzzyScorePath(relSlash, q); ok {
					scored = append(scored, quickMatch{rel: t.doc.RelPath, abs: abs, score: sc + openRank[abs]/20})
				}
			}

			sort.Slice(scored, func(i, j int) bool {
				if scored[i].score != scored[j].score {
					return scored[i].score > scored[j].score
				}
				if len(scored[i].rel) != len(scored[j].rel) {
					return len(scored[i].rel) < len(scored[j].rel)
				}
				return scored[i].rel < scored[j].rel
			})
			if len(scored) > 50 {
				scored = scored[:50]
			}

			if len(scored) == 0 {
				a.quickSelIdx = 0
			} else if a.quickSelIdx >= len(scored) {
				a.quickSelIdx = 0
			} else if a.quickSelIdx < 0 {
				a.quickSelIdx = len(scored) - 1
			}

			navMoved := false
			if len(scored) > 0 {
				if c.Shortcut(0, ui.KeyDown) {
					a.quickSelIdx = (a.quickSelIdx + 1) % len(scored)
					navMoved = true
				}
				if c.Shortcut(0, ui.KeyUp) {
					a.quickSelIdx = (a.quickSelIdx - 1 + len(scored)) % len(scored)
					navMoved = true
				}
				if submitted || c.Shortcut(0, ui.KeyEnter) {
					target := scored[a.quickSelIdx].abs
					a.quickOpen = false
					a.quickQuery = ""
					a.lastQuickQuery = ""
					a.pushHistory()
					if jumpLine > 0 {
						a.navigateTo(target, jumpLine, 1)
					} else {
						a.openFileTab(target)
					}
					return
				}
			}

			ui.Scroll(c.Key("quick-open-scroll")).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(6).Gap(2).Children(func() {
					if len(scored) == 0 {
						ui.Text(c, a.tr("未找到匹配文件", "No matching files")).FontSize(12).TextColor(p.TextMuted).Padding(12, 10)
						return
					}
					for i, m := range scored {
						idx := i
						sel := idx == a.quickSelIdx
						row := ui.Row(c.Key(m.abs)).Height(30).Padding(0, 10).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
						if sel {
							row.Background(p.Selected)
							if navMoved {
								row.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollNearest})
							}
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							theme.DrawFileIcon(c, filepath.Base(m.rel), p)
							ui.Text(c, filepath.Base(m.rel)).FontSize(12).Bold().TextColor(p.Text).SingleLine()
							dir := filepath.ToSlash(filepath.Dir(m.rel))
							if dir == "." {
								dir = ""
							}
							ui.Text(c, dir).FontSize(11).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if jumpLine > 0 && sel {
								ui.Textf(c, ":%d", jumpLine).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
							}
						})
						if row.Clicked() {
							a.quickOpen = false
							a.quickQuery = ""
							a.lastQuickQuery = ""
							a.pushHistory()
							if jumpLine > 0 {
								a.navigateTo(m.abs, jumpLine, 1)
							} else {
								a.openFileTab(m.abs)
							}
						}
					}
				})
			})

			ui.Row(c).Height(26).FillWidth().Padding(0, 12).Gap(10).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, a.tr("↑↓ 导航 · Enter 打开 · Esc 关闭", "↑↓ Navigate · Enter Open · Esc Close")).
					FontSize(10.5).TextColor(p.TextDim).Grow(1).SingleLine()
				if len(scored) > 0 {
					ui.Textf(c, a.tr("%d 项", "%d items"), len(scored)).FontSize(10.5).TextColor(p.TextDim).SingleLine()
				}
			})
		})
	})
}

func isHiddenDotPath(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			return true
		}
	}
	return false
}

// fuzzyScorePath scores a workspace-relative path against a lowercased query,
// strongly preferring filename matches (exact > prefix > substring > subsequence)
// over incidental path subsequences, and slightly deprioritizing hidden dot-folders.
func fuzzyScorePath(relSlash, q string) (int, bool) {
	lowerRel := strings.ToLower(relSlash)
	base := strings.ToLower(filepath.Base(relSlash))
	score := 0
	switch {
	case base == q:
		score = 1000
	case strings.HasPrefix(base, q):
		score = 800 - (len(base) - len(q))
	case strings.Contains(base, q):
		score = 600 - strings.Index(base, q)*3
	case fuzzyMatchSubseq(base, q):
		score = 400 - (len(base) - len(q))
	case strings.Contains(lowerRel, q):
		score = 250 - strings.Index(lowerRel, q)
	case fuzzyMatchSubseq(lowerRel, q):
		score = 100 - len(lowerRel)/4
	default:
		return 0, false
	}
	if isHiddenDotPath(relSlash) {
		score -= 120
	}
	return score, true
}

func fuzzyMatchSubseq(text, query string) bool {
	if strings.Contains(text, query) {
		return true
	}
	qi := 0
	for i := 0; i < len(text) && qi < len(query); i++ {
		if text[i] == query[qi] {
			qi++
		}
	}
	return qi == len(query)
}

func (a *App) runMainInTerminal(pkg string) {
	if pkg == "" {
		pkg = "."
	}
	projRoot := a.activeProjectRoot()
	label := "run · " + filepath.Base(pkg)
	if pkg == "." {
		label = "run · " + filepath.Base(projRoot)
	}
	cmd := "go run "
	if a.eng != nil && a.eng.UsesModReadonly() {
		cmd += "-mod=readonly "
	}
	cmd += pkg
	a.runCommandInTerminal(label, cmd, projRoot)
}

func (a *App) launchDebugCurrentPkg(mode string) {
	if mode == "debug" {
		if tab := a.currentTab(); tab != nil && isPackageMainFile(tab) {
			pkg := "."
			_, localRel := a.gitRepoPathFor(tab.doc.AbsPath)
			if dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(localRel))); dir != "." && dir != "" {
				pkg = "./" + dir
			}
			if rc := a.findMatchingRunConfig(pkg, "debug"); rc != nil {
				a.debugRunConfig(*rc)
				return
			}
			a.launchDebugPackage("debug", pkg)
			return
		}
		if rc, ok := a.pickedRunConfig(); ok && isDelveDebuggable(rc) && rc.EffectiveKind() == "go-run" {
			a.debugRunConfig(rc)
			return
		}
		if mains := a.workspaceMainPackages(); len(mains) > 0 {
			if rc := a.findMatchingRunConfig(mains[0], "debug"); rc != nil {
				a.debugRunConfig(*rc)
				return
			}
			a.launchDebugPackage("debug", mains[0])
			return
		}
	}

	pkg := "."
	if tab := a.currentTab(); tab != nil && tab.doc.RelPath != "" && !strings.HasPrefix(tab.doc.RelPath, "..") {
		dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(tab.doc.RelPath)))
		if dir != "." && dir != "" {
			pkg = "./" + dir
		}
	}
	a.launchDebugPackage(mode, pkg)
}

func (a *App) launchDebugPackage(mode, pkg string) {
	if pkg == "" {
		pkg = "."
	}
	hideSys := !a.dbgShowSystemGoroutines
	a.launchDebugConfig(pkg, dap.LaunchConfig{
		Mode:                 mode,
		Program:              pkg,
		HideSystemGoroutines: &hideSys,
	})
}

func (a *App) attachDebugPID(pid int) {
	hideSys := !a.dbgShowSystemGoroutines
	a.launchDebugConfig(fmt.Sprintf("PID %d", pid), dap.LaunchConfig{
		Mode:                 "attach",
		ProcessID:            pid,
		HideSystemGoroutines: &hideSys,
	})
}

func (a *App) attachLocalProcess(pid int) {
	a.attachPIDInput = fmt.Sprintf("%d", pid)
	a.procPickerOpen = false
	a.attachDebugPID(pid)
}

// launchDebugConfig is the unified debug launcher used by the Debug panel,
// gutter ▶ popups, Run Configurations, Tests panel, and ⌃D shortcut.
func (a *App) launchDebugConfig(label string, cfg dap.LaunchConfig) {
	if cfg.Mode == "" {
		cfg.Mode = "debug"
	}
	if cfg.Mode != "attach" && cfg.Mode != "remote" && cfg.ProcessID <= 0 && strings.TrimSpace(cfg.Program) == "" {
		cfg.Program = "."
	}
	if cfg.HideSystemGoroutines == nil {
		hideSys := !a.dbgShowSystemGoroutines
		cfg.HideSystemGoroutines = &hideSys
	}
	if label == "" {
		if cfg.Mode == "remote" && strings.TrimSpace(cfg.RemoteAddr) != "" {
			label = strings.TrimSpace(cfg.RemoteAddr)
		} else {
			label = cfg.Program
		}
	}
	cfgCopy := cfg
	a.lastDebugCfg = &cfgCopy
	a.lastDebugLabel = label
	a.selectedFrameID = 0
	a.selectedGoroutineID = 0
	a.resetDebugVarCache(true)
	a.evalOutput = ""
	a.showBottom = true
	a.bottomTab = bottomDebug
	switch cfg.Mode {
	case "remote":
		a.statusMsg = fmt.Sprintf(a.tr("正在连接远端 Delve (%s)...", "Connecting to remote Delve (%s)..."), label)
	case "attach":
		a.statusMsg = fmt.Sprintf(a.tr("正在附加 Delve 到 %s...", "Attaching Delve to %s..."), label)
	default:
		a.statusMsg = fmt.Sprintf(a.tr("正在编译并启动 Delve (%s)...", "Launching Delve (%s)..."), label)
	}

	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		_, err := eng.DebugLaunch(ctx, cfg)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					a.statusMsg = a.tr("已取消调试启动", "Debug launch cancelled")
					return
				}
				shortErr := strings.TrimSpace(err.Error())
				if nl := strings.IndexByte(shortErr, '\n'); nl > 0 {
					shortErr = strings.TrimSpace(shortErr[:nl]) + " — " + strings.TrimSpace(shortErr[nl+1:])
				}
				if len(shortErr) > 160 {
					shortErr = shortErr[:160] + "…"
				}
				a.statusMsg = a.tr("启动调试失败: ", "Debug launch failed: ") + shortErr
				a.notifyToast(a.tr("启动调试失败", "Debug Launch Failed"), shortErr, "error")
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("正在调试 %s (%s)", "Debugging %s (%s)"), label, cfg.Mode)
			}
		})
	}()
}

func (a *App) controlDebug(action string) {
	a.selectedFrameID = 0
	a.resetDebugVarCache(action == "stop")
	a.clearDebugVarEdit()
	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := eng.DebugControl(ctx, action)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.statusMsg = "Debug " + action + ": " + err.Error()
			}
		})
	}()
}

func (a *App) triggerSmartStepInto() {
	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	frameID := a.selectedFrameID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		targets, err := eng.DebugStepInTargets(ctx, frameID)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil || len(targets) <= 1 {
				if len(targets) == 1 {
					tid := targets[0].ID
					go func() {
						ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel2()
						_, _ = eng.DebugStepInTarget(ctx2, tid)
					}()
				} else {
					a.controlDebug("step_in")
				}
				return
			}
			a.smartStepTargets = targets
			a.smartStepOpen = true
		})
	}()
}

func (a *App) smartStepModal(c *ui.Context, p theme.Palette) {
	if !a.smartStepOpen || len(a.smartStepTargets) == 0 {
		return
	}
	wincFloatingCard(c, p, &a.smartStepOpen, 400, func() {
		ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Children(func() {
			ui.Text(c, fmt.Sprintf("智能步入目标 (Smart Step Into · %s)", a.shortcutHint(keymap.ActionSmartStepInto))).FontSize(12).Bold().TextColor(p.Text)
			for i, tgt := range a.smartStepTargets {
				t := tgt
				row := ui.Row(c.Key(fmt.Sprintf("sst-%d-%d", i, t.ID))).Height(26).Padding(0, 8).Gap(8).
					AlignItems(ui.Center).Radius(theme.RadiusRow)
				if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					theme.DrawIcon(c, theme.IconSmartStep, 12, p.AIViolet)
					ui.Text(c, t.Label).FontSize(12).TextColor(p.Text).Grow(1)
				})
				if row.Clicked() {
					a.smartStepOpen = false
					a.selectedFrameID = 0
					a.resetDebugVarCache(false)
					if eng := a.eng; eng != nil {
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							_, _ = eng.DebugStepInTarget(ctx, t.ID)
						}()
					}
				}
			}
		})
	})
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

func isSystemGoroutine(g dap.Goroutine) bool {
	return g.IsSystem || dap.IsRuntimeGoroutine(g.Name)
}

func filterGoroutines(all []dap.Goroutine, showSystem bool, query string) ([]dap.Goroutine, int) {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]dap.Goroutine, 0, len(all))
	hiddenSys := 0
	for _, g := range all {
		if !showSystem && isSystemGoroutine(g) {
			hiddenSys++
			continue
		}
		if q != "" {
			idTag := fmt.Sprintf("g%d", g.ID)
			idNum := strconv.Itoa(g.ID)
			if !strings.Contains(idTag, q) &&
				!strings.Contains(idNum, q) &&
				!strings.Contains(strings.ToLower(g.Name), q) &&
				!strings.Contains(strings.ToLower(g.Location), q) {
				continue
			}
		}
		out = append(out, g)
	}
	return out, hiddenSys
}

func normalizeGoroutineFuncName(name string) string {
	s := strings.TrimSpace(name)
	s = strings.TrimPrefix(s, "* ")
	s = strings.TrimSpace(s)
	for _, pref := range []string{"Goroutine ", "Thread "} {
		if strings.HasPrefix(s, pref) {
			rest := strings.TrimSpace(s[len(pref):])
			if idx := strings.IndexAny(rest, " \t:-"); idx > 0 {
				if _, err := strconv.Atoi(rest[:idx]); err == nil {
					s = strings.TrimSpace(strings.TrimLeft(rest[idx:], " \t:-"))
				}
			} else if _, err := strconv.Atoi(rest); err == nil {
				s = ""
			}
		}
	}
	// Strip trailing parenthesized source location like "(at file.go:42)" or "(file.go:42)".
	if open := strings.LastIndexByte(s, '('); open > 0 && strings.HasSuffix(s, ")") {
		inside := strings.TrimSpace(s[open+1 : len(s)-1])
		inside = strings.TrimPrefix(inside, "at ")
		if colon := strings.LastIndexByte(inside, ':'); colon > 0 && colon < len(inside)-1 {
			if _, err := strconv.Atoi(inside[colon+1:]); err == nil {
				s = strings.TrimSpace(s[:open])
			}
		}
	}
	return s
}

func goroutineGroupKey(g dap.Goroutine) string {
	if fn := normalizeGoroutineFuncName(g.Name); fn != "" {
		return fn
	}
	if loc := strings.TrimSpace(g.Location); loc != "" {
		return loc
	}
	return "<unknown>"
}

type goroutineGroup struct {
	Key   string
	Items []dap.Goroutine
}

func groupGoroutines(items []dap.Goroutine) []goroutineGroup {
	if len(items) == 0 {
		return nil
	}
	indexByKey := make(map[string]int, len(items))
	groups := make([]goroutineGroup, 0, len(items))
	for _, g := range items {
		k := goroutineGroupKey(g)
		if idx, ok := indexByKey[k]; ok {
			groups[idx].Items = append(groups[idx].Items, g)
		} else {
			indexByKey[k] = len(groups)
			groups = append(groups, goroutineGroup{Key: k, Items: []dap.Goroutine{g}})
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		return len(groups[i].Items) > len(groups[j].Items)
	})
	return groups
}

func (a *App) selectDebugGoroutine(g dap.Goroutine) {
	gid := g.ID
	gname := g.Name
	a.selectedGoroutineID = gid
	a.selectedFrameID = 0
	a.resetDebugVarCache(false)
	a.clearDebugVarEdit()
	a.statusMsg = fmt.Sprintf(a.tr("正在切换至 Goroutine #%d (%s)...", "Switching to Goroutine #%d (%s)..."), gid, gname)
	if a.eng == nil {
		return
	}
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := eng.DebugSelectThread(ctx, gid)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.statusMsg = a.tr("切换 Goroutine 失败: ", "Switch Goroutine failed: ") + err.Error()
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("已聚焦 Goroutine #%d (%s)", "Focused Goroutine #%d (%s)"), gid, gname)
			}
		})
	}()
}

func (a *App) renderGoroutineChip(c *ui.Context, p theme.Palette, dbg *dap.Snapshot, g dap.Goroutine, compactLabel bool) {
	active := g.ID == dbg.StoppedThreadID || (a.selectedGoroutineID != 0 && g.ID == a.selectedGoroutineID)
	sys := isSystemGoroutine(g)
	chip := ui.Row(c.Key(fmt.Sprintf("gor-%d", g.ID))).Height(20).Padding(0, 6).
		AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
	tip := fmt.Sprintf("G%d", g.ID)
	if g.Name != "" {
		tip += " · " + g.Name
	}
	if g.Location != "" && !strings.Contains(g.Name, g.Location) {
		tip += " (" + g.Location + ")"
	}
	chip.Tooltip(tip)
	if active {
		chip.Background(p.Selected)
	} else if chip.Hovered() {
		chip.Background(p.Hover)
	} else if compactLabel {
		chip.Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border.Alpha(0.75))
	} else {
		chip.Background(p.CardBg)
	}
	chip.Children(func() {
		lbl := fmt.Sprintf("G%d", g.ID)
		if !compactLabel && g.Name != "" {
			lbl = fmt.Sprintf("G%d · %s", g.ID, truncateRunes(g.Name, 20))
		}
		txt := ui.Text(c, lbl).FontSize(10).SingleLine()
		if active {
			txt.Bold().TextColor(p.Accent)
		} else if sys {
			txt.TextColor(p.TextDim)
		} else {
			txt.TextColor(p.TextMuted)
		}
	})
	if chip.Clicked() {
		a.selectDebugGoroutine(g)
	}
}

func filterDebugProcesses(items []dap.ProcessInfo, query string) []dap.ProcessInfo {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return items
	}
	out := make([]dap.ProcessInfo, 0, len(items))
	for _, proc := range items {
		if strings.Contains(strconv.Itoa(proc.PID), q) ||
			strings.Contains(strings.ToLower(proc.Name), q) ||
			strings.Contains(strings.ToLower(proc.Cmdline), q) {
			out = append(out, proc)
		}
	}
	return out
}

func (a *App) openProcessPickerModal() {
	a.procPickerOpen = true
	a.procPickerQuery = ""
	a.procPickerErr = ""
	a.procPickerSelIdx = 0
	a.refreshProcessPicker()
}

func (a *App) refreshProcessPicker() {
	if a.eng == nil {
		a.procPickerLoading = false
		return
	}
	a.procPickerLoading = true
	a.procPickerErr = ""
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		items, err := eng.DiscoverDebugProcesses(ctx)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			a.procPickerLoading = false
			if err != nil {
				a.procPickerErr = err.Error()
				return
			}
			a.procPickerItems = items
			a.procPickerErr = ""
			if a.procPickerSelIdx >= len(items) {
				a.procPickerSelIdx = 0
			}
		})
	}()
}

func (a *App) processPickerModal(c *ui.Context, p theme.Palette) {
	if !a.procPickerOpen {
		return
	}
	filtered := filterDebugProcesses(a.procPickerItems, a.procPickerQuery)
	if len(filtered) == 0 {
		a.procPickerSelIdx = 0
	} else if a.procPickerSelIdx < 0 || a.procPickerSelIdx >= len(filtered) {
		a.procPickerSelIdx = 0
	}

	wincDialog(c, p, &a.procPickerOpen, 640, 460, true, func() {
		ui.Column(c).Fill().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconDebug, 13, p.Accent)
				ui.Text(c, a.tr("选择本地进程附加调试 (Attach Process)", "Attach to Local Process")).
					FontSize(13).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Row(c).Height(18).Padding(0, 6).Center().Radius(9).Background(p.GroupBg).
					BorderWidth(1).BorderColor(p.Border).Shrink(0).Children(func() {
					ui.Textf(c, "%d", len(filtered)).FontSize(10.5).Bold().TextColor(p.TextMuted).FontFeatures("tnum")
				})
				if wincIconBtn(c, p, "proc-picker-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.procPickerOpen = false
				}
			})

			// Search bar + Refresh
			ui.Row(c).Height(40).Padding(0, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				sf := ui.SearchField(c.Key("proc-picker-search"), &a.procPickerQuery).Grow(1).AutoFocus().
					Placeholder(a.tr("按 PID、进程名或命令行筛选...", "Filter by PID, process name, or cmdline..."))
				if sf.Submitted() && len(filtered) > 0 {
					a.attachLocalProcess(filtered[a.procPickerSelIdx].PID)
					return
				}
				if a.procPickerLoading {
					loading.Arc(c, loading.Options{Size: 12, Color: p.Accent})
				}
				if wincPillBtn(c, p, "proc-picker-refresh", a.tr("刷新", "Refresh"), false) {
					a.refreshProcessPicker()
				}
			})

			// Process list
			ui.Scroll(c.Key("proc-picker-scroll")).Grow(1).FillWidth().Background(p.CardBg).Children(func() {
				ui.Column(c).FillWidth().Padding(8, 10).Gap(4).Children(func() {
					if a.procPickerLoading && len(a.procPickerItems) == 0 {
						ui.Column(c).FillWidth().Center().Padding(36, 12).Gap(8).Children(func() {
							loading.Arc(c, loading.Options{Size: 18, Color: p.Accent})
							ui.Text(c, a.tr("正在扫描本地进程…", "Discovering local processes…")).FontSize(12).TextColor(p.TextMuted)
						})
						return
					}
					if a.procPickerErr != "" && len(filtered) == 0 {
						ui.Column(c).FillWidth().Center().Padding(28, 12).Gap(8).Children(func() {
							theme.DrawIcon(c, theme.IconAlert, 16, p.Error)
							ui.Text(c, a.procPickerErr).FontSize(11.5).TextColor(p.Error)
							if wincPillBtn(c, p, "proc-picker-retry", a.tr("重试", "Retry"), false) {
								a.refreshProcessPicker()
							}
						})
						return
					}
					if len(filtered) == 0 {
						ui.Column(c).FillWidth().Center().Padding(32, 12).Gap(6).Children(func() {
							ui.Text(c, a.tr("未找到匹配的运行中进程", "No matching running processes")).FontSize(12).TextColor(p.TextMuted)
						})
						return
					}

					for i, item := range filtered {
						idx := i
						proc := item
						sel := idx == a.procPickerSelIdx
						row := ui.Row(c.Key(fmt.Sprintf("proc-row-%d", proc.PID))).FillWidth().
							Padding(6, 10).Gap(10).AlignItems(ui.Center).Radius(theme.RadiusRow).
							Cursor(ui.CursorPointer)
						if sel {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						} else {
							row.Background(p.GroupBg.Alpha(0.55))
						}
						attachBtnClicked := false
						row.Children(func() {
							ui.Textf(c, "%d", proc.PID).Width(56).Shrink(0).FontSize(11.5).Bold().
								FontFeatures("tnum").TextColor(p.Accent).SingleLine()

							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
									ui.Text(c, proc.Name).FontSize(12).Bold().TextColor(p.Text).SingleLine().Ellipsis("…")
									if proc.InWorkspace {
										ui.Row(c).Height(16).Padding(0, 5).Center().Radius(4).Shrink(0).
											Background(p.Accent.Alpha(0.16)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.45)).Children(func() {
											ui.Text(c, "Workspace").FontSize(9.5).Bold().TextColor(p.Accent).SingleLine()
										})
									}
									if proc.IsGo {
										ui.Row(c).Height(16).Padding(0, 5).Center().Radius(4).Shrink(0).
											Background(p.Success.Alpha(0.16)).BorderWidth(1).BorderColor(p.Success.Alpha(0.45)).Children(func() {
											ui.Text(c, "Go").FontSize(9.5).Bold().TextColor(p.Success).SingleLine()
										})
									}
								})
								if cmd := strings.TrimSpace(proc.Cmdline); cmd != "" {
									ui.Text(c, truncateRunes(cmd, 140)).FontSize(10.5).TextColor(p.TextDim).
										SingleLine().Ellipsis("…")
								}
							})

							if wincPillBtn(c, p, fmt.Sprintf("proc-attach-%d", proc.PID), "Attach PID", sel) {
								attachBtnClicked = true
							}
						})
						if attachBtnClicked || row.Clicked() {
							a.procPickerSelIdx = idx
							a.attachLocalProcess(proc.PID)
							return
						}
					}
				})
			})

			// Footer: manual PID fallback + cancel
			ui.Row(c).Height(48).Padding(0, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, a.tr("手动 PID:", "Manual PID:")).FontSize(11).TextColor(p.TextMuted).Shrink(0)
				pidInp := ui.TextInput(c.Key("proc-picker-manual-pid"), &a.attachPIDInput).
					Width(120).Height(26).Placeholder("PID...")
				manualAttach := wincPillBtn(c, p, "proc-picker-manual-btn", a.tr("手动 Attach", "Manual Attach"), false)
				if (manualAttach || pidInp.Submitted()) && strings.TrimSpace(a.attachPIDInput) != "" {
					if pid, err := strconv.Atoi(strings.TrimSpace(a.attachPIDInput)); err == nil && pid > 0 {
						a.attachLocalProcess(pid)
						return
					}
					a.notifyToast(a.tr("无效 PID", "Invalid PID"), a.tr("请输入有效的数字进程 ID", "Please enter a valid numeric process ID"), "warning")
				}
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "proc-picker-cancel", a.tr("取消", "Cancel"), false) {
					a.procPickerOpen = false
				}
			})
		})
	})
}

func canonicalRemoteAttachRootDir(rootDir string) string {
	rootDir = strings.TrimSpace(rootDir)
	if rootDir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(rootDir); err == nil && strings.TrimSpace(resolved) != "" {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(rootDir)
}

func (a *App) openRemoteAttachModal() {
	a.remoteAttachOpen = true
	if strings.TrimSpace(a.remoteAttachAddr) == "" {
		a.remoteAttachAddr = "127.0.0.1:2345"
	}
	if strings.TrimSpace(a.remoteAttachSubPaths) == "" && a.eng != nil {
		if root := canonicalRemoteAttachRootDir(a.eng.RootDir()); root != "" {
			a.remoteAttachSubPaths = root + "=/app"
		}
	}
}

func (a *App) saveRemoteAttachAsRunConfig() (config.RunConfig, bool) {
	addr := strings.TrimSpace(a.remoteAttachAddr)
	if addr == "" {
		a.notifyToast(a.tr("缺少远端地址", "Missing Remote Addr"), a.tr("请输入 host:port（如 127.0.0.1:2345）", "Please enter host:port (e.g. 127.0.0.1:2345)"), "warning")
		return config.RunConfig{}, false
	}
	taken := make(map[string]bool, len(a.runConfigs.Configs))
	for _, rc := range a.runConfigs.Configs {
		taken[rc.Name] = true
	}
	baseName := fmt.Sprintf("Remote Delve (%s)", addr)
	name := baseName
	for n := 2; taken[name]; n++ {
		name = fmt.Sprintf("%s #%d", baseName, n)
	}
	hideSys := !a.dbgShowSystemGoroutines
	rc := config.RunConfig{
		Name:                 name,
		Kind:                 "go-remote",
		Mode:                 "remote",
		RemoteAddr:           addr,
		SubstitutePath:       config.ParseSubstitutePaths(a.remoteAttachSubPaths),
		HideSystemGoroutines: &hideSys,
	}
	a.runConfigs.Configs = append(a.runConfigs.Configs, rc)
	a.runConfigSelIdx = len(a.runConfigs.Configs) - 1
	a.runConfigs.Active = rc.Name
	a.runConfigSubPathsKey = ""
	a.persistRunConfigs()
	a.notifyToast(a.tr("已保存远端调试配置", "Saved Remote Debug Config"), rc.Name, "success")
	return rc, true
}

func (a *App) remoteAttachModal(c *ui.Context, p theme.Palette) {
	if !a.remoteAttachOpen {
		return
	}
	wincDialog(c, p, &a.remoteAttachOpen, 540, 340, true, func() {
		ui.Column(c).Fill().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconGlobe, 13, p.Accent)
				ui.Text(c, a.tr("连接远端 Delve 调试器 (Remote Attach)", "Attach to Remote Delve")).
					FontSize(13).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if wincIconBtn(c, p, "remote-attach-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.remoteAttachOpen = false
				}
			})

			// Form body
			var submitted bool
			ui.Column(c).Grow(1).FillWidth().Padding(14, 16).Gap(10).Children(func() {
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, a.tr("远端地址 (Remote Addr)", "Remote Addr")).
						FontSize(11.5).Bold().TextColor(p.TextMuted)
					addrInp := ui.TextInput(c.Key("remote-attach-addr"), &a.remoteAttachAddr).
						FillWidth().Height(28).AutoFocus().Placeholder("127.0.0.1:2345")
					if addrInp.Submitted() {
						submitted = true
					}
				})

				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, a.tr("路径映射 (SubstitutePath · local=remote，多条用 ; 分隔)", "SubstitutePath (local=remote, separated by ;)")).
						FontSize(11.5).Bold().TextColor(p.TextMuted)
					subInp := ui.TextInput(c.Key("remote-attach-subpaths"), &a.remoteAttachSubPaths).
						FillWidth().Height(28).Placeholder(a.tr("/本地目录=/app; /本地依赖=/go/pkg/mod", "/local/path=/app; /local/vendor=/go/pkg/mod"))
					if subInp.Submitted() {
						submitted = true
					}
				})

				ui.Column(c).FillWidth().Padding(8, 10).Gap(3).Radius(theme.RadiusRow).
					Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					ui.Text(c, a.tr("在远端主机或容器内使用以下 headless 命令启动 Delve：", "Start headless Delve on the remote host or container:")).
						FontSize(10.5).TextColor(p.TextMuted)
					cmdTxt := ui.Text(c, "dlv debug --headless --listen=:2345 --api-version=2 --accept-multiclient").
						FontSize(10.5).TextColor(p.Accent).Selectable()
					if a.cfg.FontFamily != "" {
						cmdTxt.Font(a.cfg.FontFamily)
					}
				})
			})

			// Footer
			ui.Row(c).Height(48).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				if wincPillBtn(c, p, "remote-attach-save", a.tr("保存为运行配置", "Save as Run Config"), false) {
					a.saveRemoteAttachAsRunConfig()
				}
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "remote-attach-cancel", a.tr("取消", "Cancel"), false) {
					a.remoteAttachOpen = false
				}
				connectClicked := wincPillBtn(c, p, "remote-attach-connect", a.tr("连接远端 Delve (Attach)", "Attach Remote Delve"), true)
				if connectClicked || submitted {
					addr := strings.TrimSpace(a.remoteAttachAddr)
					if addr == "" {
						a.notifyToast(a.tr("缺少远端地址", "Missing Remote Addr"), a.tr("请输入 host:port（如 127.0.0.1:2345）", "Please enter host:port (e.g. 127.0.0.1:2345)"), "warning")
						return
					}
					hideSys := !a.dbgShowSystemGoroutines
					subPaths := toDAPPathMappings(config.ParseSubstitutePaths(a.remoteAttachSubPaths))
					a.remoteAttachOpen = false
					a.launchDebugConfig("remote "+addr, dap.LaunchConfig{
						Mode:                 "remote",
						RemoteAddr:           addr,
						SubstitutePath:       subPaths,
						HideSystemGoroutines: &hideSys,
					})
				}
			})
		})
	})
}

func (a *App) openGoroutineDump() {
	a.dbgDumpOpen = true
	a.dbgDumpTitle = fmt.Sprintf(a.tr("Goroutine 堆栈快照 (%s)", "Goroutine Dump (%s)"), time.Now().Format("15:04:05"))
	a.dbgDumpContent = ""
	if a.eng == nil {
		a.dbgDumpLoading = false
		a.dbgDumpContent = a.tr("当前无可用调试引擎。", "No active debug engine.")
		return
	}
	a.dbgDumpLoading = true
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		dump, err := eng.DebugDumpGoroutines(ctx)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			a.dbgDumpLoading = false
			if err != nil {
				a.dbgDumpContent = a.tr("导出 Goroutine Dump 失败：\n", "Failed to capture goroutine dump:\n") + err.Error()
				a.notifyToast(a.tr("导出 Dump 失败", "Goroutine Dump Failed"), err.Error(), "error")
				return
			}
			a.dbgDumpContent = dump
		})
	}()
}

func (a *App) saveGoroutineDumpFile(openInTab bool) {
	if strings.TrimSpace(a.dbgDumpContent) == "" {
		return
	}
	ts := time.Now().Format("20060102-150405")
	var targetPath string
	if openInTab {
		targetPath = filepath.Join(os.TempDir(), fmt.Sprintf("gode-goroutines-%s.txt", ts))
	} else if a.eng != nil && strings.TrimSpace(a.eng.RootDir()) != "" {
		targetPath = filepath.Join(a.eng.RootDir(), fmt.Sprintf("goroutines-%s.txt", ts))
	} else {
		targetPath = filepath.Join(os.TempDir(), fmt.Sprintf("goroutines-%s.txt", ts))
	}
	if err := os.WriteFile(targetPath, []byte(a.dbgDumpContent), 0o644); err != nil {
		a.notifyToast(a.tr("保存 Dump 文件失败", "Failed to Save Dump File"), err.Error(), "error")
		return
	}
	if openInTab {
		a.dbgDumpOpen = false
		a.openFileTab(targetPath)
		a.notifyToast(a.tr("已在新标签页打开 Dump", "Opened Dump in Tab"), filepath.Base(targetPath), "info")
		return
	}
	a.requestFilesRefresh()
	a.notifyToast(a.tr("已保存 Dump 文件", "Saved Dump File"), filepath.Base(targetPath), "success")
}

func (a *App) goroutineDumpModal(c *ui.Context, p theme.Palette) {
	if !a.dbgDumpOpen {
		return
	}
	title := strings.TrimSpace(a.dbgDumpTitle)
	if title == "" {
		title = a.tr("Goroutine 堆栈快照", "Goroutine Dump")
	}
	hasContent := !a.dbgDumpLoading && strings.TrimSpace(a.dbgDumpContent) != ""
	lineCount := 0
	if hasContent {
		lineCount = strings.Count(a.dbgDumpContent, "\n") + 1
	}

	wincDialog(c, p, &a.dbgDumpOpen, 760, 540, true, func() {
		ui.Column(c).Fill().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconCode, 13, p.Accent)
				ui.Text(c, title).FontSize(13).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if wincIconBtn(c, p, "dbg-dump-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.dbgDumpOpen = false
				}
			})

			// Toolbar
			ui.Row(c).Height(36).Padding(0, 12).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				if a.dbgDumpLoading {
					loading.Arc(c, loading.Options{Size: 11, Color: p.Accent})
					ui.Text(c, a.tr("正在抓取全部 Goroutine 调用栈…", "Capturing goroutine stacks…")).
						FontSize(10.5).TextColor(p.Accent).SingleLine()
				} else if hasContent {
					ui.Textf(c, a.tr("%d 行 · %d B", "%d lines · %d B"), lineCount, len(a.dbgDumpContent)).
						FontSize(10.5).TextColor(p.TextDim).FontFeatures("tnum").SingleLine()
				} else {
					ui.Text(c, a.tr("暂无快照内容", "No dump content")).FontSize(10.5).TextColor(p.TextDim).SingleLine()
				}
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "dbg-dump-copy", a.tr("复制全部", "Copy All"), false) && hasContent {
					c.WriteClipboard(a.dbgDumpContent)
					a.notifyToast(a.tr("已复制全部 Goroutine Dump", "Copied Goroutine Dump"), fmt.Sprintf("%d lines", lineCount), "info")
				}
				if wincPillBtn(c, p, "dbg-dump-save", a.tr("保存 Dump 文件", "Save Dump File"), false) && hasContent {
					a.saveGoroutineDumpFile(false)
				}
				if wincPillBtn(c, p, "dbg-dump-open-tab", a.tr("在新标签页打开", "Open in New Tab"), true) && hasContent {
					a.saveGoroutineDumpFile(true)
				}
			})

			// Read-only monospace scroll view
			fontSize := float32(11.5)
			if a.cfg.FontSize > 0 {
				fontSize = max(float32(10.5), min(float32(13.5), a.cfg.FontSize-1))
			}
			ui.Scroll(c.Key("dbg-dump-scroll")).Grow(1).FillWidth().Background(p.CardBg).Children(func() {
				ui.Column(c).FillWidth().Padding(12, 14).Children(func() {
					if a.dbgDumpLoading {
						ui.Column(c).FillWidth().Center().Padding(40, 12).Gap(8).Children(func() {
							loading.Arc(c, loading.Options{Size: 18, Color: p.Accent})
							ui.Text(c, a.tr("正在从 Delve 获取 Goroutine 堆栈快照…", "Fetching goroutine dump from Delve…")).
								FontSize(12).TextColor(p.TextMuted)
						})
						return
					}
					body := a.dbgDumpContent
					if strings.TrimSpace(body) == "" {
						ui.Text(c, a.tr("暂无 Goroutine Dump 内容。", "No goroutine dump content.")).
							FontSize(11.5).TextColor(p.TextDim)
						return
					}
					txt := ui.Text(c.Key("dbg-dump-body"), body).
						FontSize(fontSize).TextColor(p.Text).Selectable().FillWidth()
					if a.cfg.FontFamily != "" {
						txt.Font(a.cfg.FontFamily)
					}
				})
			})
		})
	})
}

func (a *App) clearDebugVarEdit() {
	a.dbgEditVarKey = ""
	a.dbgEditVarParentRef = 0
	a.dbgEditVarName = ""
	a.dbgEditVarInput = ""
	a.dbgEditVarFocusPending = false
}

type debugVarTreeState struct {
	stopKey           string
	lastRootVarSig    string
	varGen            uint64
	expandedPaths     map[string]bool
	fetchingRefs      map[int]uint64
	failedRefs        map[int]uint64
	lastWatchValByRef map[int]string
}

var (
	debugVarStateMu sync.Mutex
	debugVarStates  = make(map[weak.Pointer[App]]*debugVarTreeState)

	debugExpandVariableFunc = func(ctx context.Context, eng *engine.Engine, ref int) ([]dap.Variable, error) {
		if eng == nil {
			return nil, nil
		}
		return eng.DebugExpandVariable(ctx, ref)
	}
	debugPostUIFunc = func(a *App, fn func()) {
		a.postUI(fn)
	}
)

func (a *App) debugVarState() *debugVarTreeState {
	wp := weak.Make(a)
	debugVarStateMu.Lock()
	st, ok := debugVarStates[wp]
	if !ok {
		st = &debugVarTreeState{
			varGen:            1,
			expandedPaths:     make(map[string]bool),
			fetchingRefs:      make(map[int]uint64),
			failedRefs:        make(map[int]uint64),
			lastWatchValByRef: make(map[int]string),
		}
		debugVarStates[wp] = st
		debugVarStateMu.Unlock()
		runtime.AddCleanup(a, func(k weak.Pointer[App]) {
			debugVarStateMu.Lock()
			delete(debugVarStates, k)
			debugVarStateMu.Unlock()
		}, wp)
		return st
	}
	debugVarStateMu.Unlock()
	return st
}

func escapeVarPathSeg(seg string) string {
	seg = strings.ReplaceAll(seg, "%", "%25")
	seg = strings.ReplaceAll(seg, "/", "%2F")
	seg = strings.ReplaceAll(seg, "#", "%23")
	return seg
}

func siblingVarPaths(parentPath string, vars []dap.Variable) []string {
	out := make([]string, len(vars))
	counts := make(map[string]int, len(vars))
	for i, v := range vars {
		counts[v.Name]++
		n := counts[v.Name]
		seg := escapeVarPathSeg(v.Name)
		if n > 1 {
			out[i] = fmt.Sprintf("%s/%s#%d", parentPath, seg, n)
		} else {
			out[i] = parentPath + "/" + seg
		}
	}
	return out
}

func activeDebugFrameName(dbg *dap.Snapshot, selectedFrameID int) string {
	if dbg == nil || len(dbg.Stack) == 0 {
		return ""
	}
	targetID := dbg.ActiveFrameID
	if targetID == 0 {
		targetID = selectedFrameID
	}
	if targetID != 0 {
		for _, f := range dbg.Stack {
			if f.ID == targetID {
				return f.Name
			}
		}
	}
	if dbg.CurrentPath != "" && dbg.CurrentLine > 0 {
		for _, f := range dbg.Stack {
			if f.Path == dbg.CurrentPath && f.Line == dbg.CurrentLine {
				return f.Name
			}
		}
	}
	return dbg.Stack[0].Name
}

func debugVarStopKey(dbg *dap.Snapshot, state string) string {
	if dbg == nil || state != "paused" {
		return "state:" + state
	}
	var b strings.Builder
	fmt.Fprintf(&b, "paused|t=%d|f=%d|p=%s|l=%d|r=%s|sn=%d",
		dbg.StoppedThreadID, dbg.ActiveFrameID, dbg.CurrentPath, dbg.CurrentLine, dbg.StopReason, len(dbg.Stack))
	if len(dbg.Stack) > 0 {
		top := dbg.Stack[0]
		fmt.Fprintf(&b, "|s0=%d:%s:%s:%d", top.ID, top.Name, top.Path, top.Line)
	}
	if len(dbg.Stack) > 1 {
		bot := dbg.Stack[len(dbg.Stack)-1]
		fmt.Fprintf(&b, "|sl=%d:%s:%d", bot.ID, bot.Name, bot.Line)
	}
	return b.String()
}

func debugRootVariablesSignature(vars []dap.Variable) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d", len(vars))
	for _, v := range vars {
		fmt.Fprintf(&b, "|%s\x00%s\x00%s\x00%d\x00%d", v.Name, v.Type, v.Value, v.Ref, v.ParentRef)
	}
	return b.String()
}

func (a *App) resetDebugVarCache(clearExpandedPaths bool) {
	st := a.debugVarState()
	st.varGen++
	a.expandedVars = make(map[int]bool)
	a.varChildren = make(map[int][]dap.Variable)
	clear(st.fetchingRefs)
	clear(st.failedRefs)
	clear(st.lastWatchValByRef)
	if clearExpandedPaths {
		clear(st.expandedPaths)
		st.stopKey = ""
		st.lastRootVarSig = ""
	}
}

// syncDebugVarState invalidates cached DAP variable children and ephemeral ref-keyed
// expansion entries whenever the debuggee stops at a new location/frame/thread (including
// async breakpoint hits or MCP steps) or refreshes root variable handles after SetVariable,
// while preserving path-keyed expanded state so matching trees stay open and refetch fresh data.
func (a *App) syncDebugVarState(dbg *dap.Snapshot, state string) {
	st := a.debugVarState()
	stopKey := debugVarStopKey(dbg, state)
	if state != "paused" {
		if st.stopKey != stopKey {
			clearPaths := state == "idle" || state == "exited" || state == "error"
			a.resetDebugVarCache(clearPaths)
			a.clearDebugVarEdit()
			st.stopKey = stopKey
			st.lastRootVarSig = ""
		}
		return
	}

	rootSig := debugRootVariablesSignature(dbg.Variables)
	switch {
	case st.stopKey == "":
		st.stopKey = stopKey
		st.lastRootVarSig = rootSig
	case st.stopKey != stopKey:
		a.resetDebugVarCache(false)
		a.clearDebugVarEdit()
		st.stopKey = stopKey
		st.lastRootVarSig = rootSig
	case st.lastRootVarSig != rootSig:
		a.resetDebugVarCache(false)
		st.lastRootVarSig = rootSig
	}

	for _, w := range dbg.Watches {
		if w.Ref <= 0 {
			continue
		}
		wSig := w.Name + "\x00" + w.Type + "\x00" + w.Value
		if prev, existed := st.lastWatchValByRef[w.Ref]; existed && prev != wSig {
			delete(a.varChildren, w.Ref)
			delete(st.fetchingRefs, w.Ref)
			delete(st.failedRefs, w.Ref)
		}
		st.lastWatchValByRef[w.Ref] = wSig
	}
}

func (a *App) isDebugVarExpanded(varPath string, ref int) bool {
	if ref <= 0 {
		return false
	}
	st := a.debugVarState()
	if !st.expandedPaths[varPath] {
		return false
	}
	if a.expandedVars == nil {
		a.expandedVars = make(map[int]bool)
	}
	a.expandedVars[ref] = true
	a.ensureDebugVarChildren(ref)
	return true
}

func (a *App) ensureDebugVarChildren(ref int) {
	if ref <= 0 || a.eng == nil {
		return
	}
	if _, loaded := a.varChildren[ref]; loaded {
		return
	}
	st := a.debugVarState()
	gen := st.varGen
	if g, ok := st.fetchingRefs[ref]; ok && g == gen {
		return
	}
	if g, ok := st.failedRefs[ref]; ok && g == gen {
		return
	}
	st.fetchingRefs[ref] = gen
	eng := a.eng
	expandFn := debugExpandVariableFunc
	postUI := debugPostUIFunc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		children, err := expandFn(ctx, eng, ref)
		postUI(a, func() {
			if a.eng != eng {
				return
			}
			a.applyDebugVarChildren(ref, gen, children, err)
		})
	}()
}

func (a *App) applyDebugVarChildren(ref int, gen uint64, children []dap.Variable, err error) {
	st := a.debugVarState()
	if st.fetchingRefs[ref] == gen {
		delete(st.fetchingRefs, ref)
	}
	if st.varGen != gen {
		return
	}
	if err != nil {
		st.failedRefs[ref] = gen
		return
	}
	if a.varChildren == nil {
		a.varChildren = make(map[int][]dap.Variable)
	}
	if children == nil {
		children = []dap.Variable{}
	}
	a.varChildren[ref] = children
}

func (a *App) toggleExpandDebugVar(varPath string, ref int) {
	if ref <= 0 {
		return
	}
	st := a.debugVarState()
	if st.expandedPaths[varPath] {
		delete(st.expandedPaths, varPath)
		delete(a.expandedVars, ref)
		delete(st.failedRefs, ref)
		return
	}
	st.expandedPaths[varPath] = true
	if a.expandedVars == nil {
		a.expandedVars = make(map[int]bool)
	}
	a.expandedVars[ref] = true
	delete(st.failedRefs, ref)
	a.ensureDebugVarChildren(ref)
}

func (a *App) addDebugWatch(expr string) {
	expr = strings.TrimSpace(expr)
	if a.eng == nil || expr == "" {
		return
	}
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := eng.AddDebugWatch(ctx, expr)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.notifyToast(a.tr("添加 Watch 失败", "Failed to Add Watch"), err.Error(), "error")
			}
		})
	}()
}

func (a *App) updateDebugWatch(idx int, expr string) {
	expr = strings.TrimSpace(expr)
	if a.eng == nil || expr == "" {
		return
	}
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := eng.UpdateDebugWatch(ctx, idx, expr)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.notifyToast(a.tr("更新 Watch 失败", "Failed to Update Watch"), err.Error(), "error")
			}
		})
	}()
}

func (a *App) removeDebugWatch(idx int) {
	if a.eng == nil {
		return
	}
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := eng.RemoveDebugWatch(ctx, idx)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.notifyToast(a.tr("移除 Watch 失败", "Failed to Remove Watch"), err.Error(), "error")
			}
		})
	}()
}

func (a *App) submitDebugSetVariable(parentRef int, name, value string) {
	if a.eng == nil || parentRef <= 0 || strings.TrimSpace(name) == "" {
		return
	}
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		updated, err := eng.DebugSetVariable(ctx, parentRef, name, value)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.statusMsg = a.tr("修改变量值失败: ", "Set variable failed: ") + err.Error()
				a.notifyToast(a.tr("修改变量值失败", "Failed to Set Variable"), err.Error(), "error")
				return
			}
			if children, ok := a.varChildren[parentRef]; ok {
				for i := range children {
					if children[i].Name == name {
						oldRef := children[i].Ref
						children[i].Value = updated.Value
						if updated.Type != "" {
							children[i].Type = updated.Type
						}
						if updated.Ref != 0 {
							children[i].Ref = updated.Ref
						}
						if oldRef != 0 && oldRef != children[i].Ref {
							delete(a.varChildren, oldRef)
							delete(a.expandedVars, oldRef)
						} else if children[i].Ref != 0 {
							delete(a.varChildren, children[i].Ref)
						}
						break
					}
				}
				a.varChildren[parentRef] = children
			}
			a.statusMsg = fmt.Sprintf("%s = %s", name, updated.Value)
			a.notifyToast(a.tr("已修改变量值", "Variable Updated"), fmt.Sprintf("%s = %s", name, updated.Value), "success")
		})
	}()
}

func (a *App) runDebugEval(expr string) {
	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	frameID := a.selectedFrameID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := eng.DebugEval(ctx, expr, frameID)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.evalOutput = "err: " + err.Error()
				a.evalHistory = append([]evalHistoryItem{{Expr: expr, Output: err.Error(), IsErr: true}}, a.evalHistory...)
			} else {
				out := res.Result
				if res.Type != "" {
					out = fmt.Sprintf("%s (%s)", res.Result, res.Type)
				}
				a.evalOutput = fmt.Sprintf("%s => %s", res.Expression, out)
				a.evalHistory = append([]evalHistoryItem{{Expr: res.Expression, Output: out}}, a.evalHistory...)
			}
			if len(a.evalHistory) > 30 {
				a.evalHistory = a.evalHistory[:30]
			}
		})
	}()
}

func (a *App) runCurrentPkgTests() {
	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	pkg := "./..."
	if tab := a.currentTab(); tab != nil && tab.doc.RelPath != "" && !strings.HasPrefix(tab.doc.RelPath, "..") {
		dir := filepath.ToSlash(filepath.Dir(tab.doc.RelPath))
		if dir != "." && dir != "" {
			pkg = "./" + dir
		}
	}
	a.showBottom = true
	a.bottomTab = bottomTests
	a.testRunning = true
	a.statusMsg = fmt.Sprintf(a.tr("正在运行 go test %s...", "Running go test %s..."), pkg)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		rep, err := eng.RunTests(ctx, gotools.TestRequest{Package: pkg})
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			a.testRunning = false
			if err != nil {
				a.statusMsg = a.tr("测试运行失败: ", "Tests failed: ") + err.Error()
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("Tests %s: %d 通过, %d 失败", "Tests %s: %d passed, %d failed"), pkg, rep.Passed, rep.Failed)
			}
		})
	}()
}

func (a *App) runCurrentPkgProfile(kind string) {
	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	pkg := "."
	if tab := a.currentTab(); tab != nil && tab.doc.RelPath != "" && !strings.HasPrefix(tab.doc.RelPath, "..") {
		dir := filepath.ToSlash(filepath.Dir(tab.doc.RelPath))
		if dir != "." && dir != "" {
			pkg = "./" + dir
		}
	}
	a.showBottom = true
	a.bottomTab = bottomProfiler
	a.resetProfileDiffState()
	a.statusMsg = fmt.Sprintf(a.tr("正在采集 %s (%s)...", "Profiling %s (%s)..."), pkg, kind)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, err := eng.RunProfile(ctx, gotools.ProfileRequest{Kind: kind, Package: pkg})
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.statusMsg = "Profile: " + err.Error()
			} else {
				a.resetProfileDiffState()
				a.statusMsg = a.tr("性能采样完成: ", "Profile complete: ") + pkg
			}
		})
	}()
}
