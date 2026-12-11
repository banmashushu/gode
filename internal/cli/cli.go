// Package cli implements Gode's entry point for both GUI and stdio MCP modes.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/buildinfo"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/ipc"
	"gode/internal/mcpserver"
	godeui "gode/internal/ui"
)

// CLIArgs holds parsed command-line options for Gode.
type CLIArgs struct {
	MCP           bool
	RequireAttach bool
	Headless      bool
	ShowVersion   bool
	NewWindow     bool
	InstallCLI    bool
	DiffMode      bool
	DiffFileA     string
	DiffFileB     string
	Target        string
}

var (
	pendingDiffMu    sync.RWMutex
	pendingDiffFileA string
	pendingDiffFileB string
)

// PendingDiffFiles returns any file pair requested via `gode --diff <fileA> <fileB>`.
func PendingDiffFiles() (string, string) {
	pendingDiffMu.RLock()
	defer pendingDiffMu.RUnlock()
	return pendingDiffFileA, pendingDiffFileB
}

func setPendingDiffFiles(a, b string) {
	pendingDiffMu.Lock()
	pendingDiffFileA = a
	pendingDiffFileB = b
	pendingDiffMu.Unlock()
}

// ParseCLIArgs parses command-line flags and positional arguments for Gode.
func ParseCLIArgs(args []string) (CLIArgs, error) {
	var out CLIArgs
	fs := flag.NewFlagSet("gode", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&out.MCP, "mcp", false, "run as an MCP server over stdio (attaches/late-attaches to live GUI if open, otherwise runs headless)")
	fs.BoolVar(&out.Headless, "headless", false, "force standalone headless engine in --mcp mode even if GUI is open")
	fs.BoolVar(&out.RequireAttach, "require-attach", false, "use the existing workspace engine exclusively in --mcp mode")
	fs.BoolVar(&out.ShowVersion, "version", false, "print Gode version and build info")
	fs.BoolVar(&out.NewWindow, "new-window", false, "always open a new Gode window instead of reusing an existing instance")
	fs.BoolVar(&out.NewWindow, "n", false, "shorthand for --new-window")
	fs.BoolVar(&out.InstallCLI, "install-cli", false, "install the 'gode' command-line launcher into PATH")
	fs.BoolVar(&out.DiffMode, "diff", false, "compare two files side-by-side: gode --diff <fileA> <fileB>")

	if err := fs.Parse(filterLaunchArgs(args)); err != nil {
		return out, err
	}
	if out.RequireAttach && (!out.MCP || out.Headless || out.DiffMode || out.InstallCLI || out.NewWindow) {
		return out, errors.New("--require-attach requires --mcp and is incompatible with --headless or GUI flags")
	}
	if out.DiffMode {
		if fs.NArg() < 2 {
			return out, errors.New("--diff requires two file arguments: gode --diff <fileA> <fileB>")
		}
		out.DiffFileA = fs.Arg(0)
		out.DiffFileB = fs.Arg(1)
		return out, nil
	}
	if fs.NArg() > 0 {
		out.Target = fs.Arg(0)
	}
	return out, nil
}

func configureRuntimeMemory() {
	// Keep Go GC responsive for a desktop IDE with large repos, PDF/XLSX previews,
	// and AI buffers while still honoring explicit GOGC / GOMEMLIMIT overrides.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(75)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(512 << 20)
	}
}

// Run parses command-line flags and launches Gode in GUI or MCP mode.
func Run() {
	configureRuntimeMemory()
	parsed, err := ParseCLIArgs(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(os.Stdout)
			return
		}
		fmt.Fprintf(os.Stderr, "gode: %v\n", err)
		printUsage(os.Stderr)
		os.Exit(2)
	}

	if parsed.ShowVersion {
		info := buildinfo.Current()
		fmt.Printf("Gode %s (%s/%s, %s)\n", info.Label(), info.OS, info.Arch, info.GoVersion)
		return
	}

	if parsed.InstallCLI {
		installed, err := InstallCLI()
		if err != nil {
			fmt.Fprintf(os.Stderr, "gode --install-cli failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Installed Gode CLI launcher at %s\n", installed)
		return
	}

	hydrateLoginShellEnv()

	if parsed.DiffMode {
		absA, errA := filepath.Abs(parsed.DiffFileA)
		absB, errB := filepath.Abs(parsed.DiffFileB)
		if errA != nil || errB != nil {
			fmt.Fprintf(os.Stderr, "gode --diff: resolve paths: %v %v\n", errA, errB)
			os.Exit(2)
		}
		setPendingDiffFiles(absA, absB)
		_ = os.Setenv("GODE_DIFF_LEFT", absA)
		_ = os.Setenv("GODE_DIFF_RIGHT", absB)
		rootDir := findWorkspaceRoot(filepath.Dir(absA))
		runGUI(rootDir, absA, 0, 0, nil, true)
		return
	}

	var rootDir, initFile string
	var initLine, initCol int
	var extraWorkspaces []string
	var skipWindowSessionPersist bool
	if parsed.Target != "" {
		rootDir, initFile, initLine, initCol = resolveCLIArg(parsed.Target)
		skipWindowSessionPersist = shouldSkipWindowSessionPersist(false, true, false, config.LoadOpenWindows())
	} else {
		cwd, _ := os.Getwd()
		if parsed.MCP {
			rootDir, initFile, initLine, initCol = resolveCLIArg(".")
		} else {
			cfg := config.Load(config.DefaultPath())
			savedDisk := config.LoadOpenWindows()
			var savedOpen []string
			if cfg.RestoreLastWorkspace {
				savedOpen = savedDisk
			}
			workspaces, fromExplicitCWD := resolveDefaultGUIWorkspacesWithSource(cwd, cfg, savedOpen)
			rootDir = workspaces[0]
			if len(workspaces) > 1 {
				extraWorkspaces = workspaces[1:]
			}
			skipWindowSessionPersist = shouldSkipWindowSessionPersist(false, false, fromExplicitCWD, savedDisk)
		}
	}

	if parsed.MCP {
		if err := runMCP(rootDir, parsed.Headless, parsed.RequireAttach); err != nil {
			log.Fatalf("gode MCP exited: %v", err)
		}
		return
	}

	// If a live Gode GUI is already serving this workspace and user passed a file[:line[:col]],
	// jump directly inside the existing GUI window unless --new-window / -n was requested.
	if !parsed.NewWindow && initFile != "" {
		if cli, err := ipc.Dial(rootDir); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, openErr := cli.OpenFile(ctx, initFile, max(1, initLine), max(1, initCol))
			cancel()
			_ = cli.Close()
			if openErr == nil {
				return
			}
		}
	}

	runGUI(rootDir, initFile, initLine, initCol, extraWorkspaces, skipWindowSessionPersist)
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: gode [flags] [path[:line[:col]] | gode://file/path[:line[:col]]]")
	fmt.Fprintln(w, "  --diff <fileA> <fileB>  Compare two files side-by-side")
	fmt.Fprintln(w, "  -n, --new-window        Always open a new window")
	fmt.Fprintln(w, "  --install-cli           Install the 'gode' CLI launcher into PATH")
	fmt.Fprintln(w, "  --mcp                   Run as an MCP server over stdio")
	fmt.Fprintln(w, "  --headless              Force standalone headless engine in --mcp mode")
	fmt.Fprintln(w, "  --require-attach        Connect only to an existing workspace engine in --mcp mode")
	fmt.Fprintln(w, "  --version               Print Gode version and build info")
}

// InstallCLI installs a `gode` command-line launcher symlink (or Windows .cmd shim)
// pointing to the currently running Gode executable (including macOS .app bundles).
// On Unix it prefers /usr/local/bin/gode (or /opt/homebrew/bin/gode), falling back
// to ~/.local/bin/gode when elevated permissions are unavailable.
func InstallCLI() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate current executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		var candidates []string
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			candidates = append(candidates, filepath.Join(localAppData, "Gode", "bin", "gode.cmd"))
		}
		if home != "" {
			candidates = append(candidates, filepath.Join(home, ".local", "bin", "gode.cmd"))
		}
		return installWindowsShim(exe, candidates)
	}

	candidates := []string{"/usr/local/bin/gode"}
	if runtime.GOOS == "darwin" {
		if info, err := os.Stat("/opt/homebrew/bin"); err == nil && info.IsDir() {
			candidates = append(candidates, "/opt/homebrew/bin/gode")
		}
	}
	if home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "gode"))
	}
	return installCLITo(exe, candidates)
}

func installCLITo(exePath string, candidates []string) (string, error) {
	var lastErr error
	for _, target := range candidates {
		dir := filepath.Dir(target)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			lastErr = err
			continue
		}
		if info, err := os.Lstat(target); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if existing, rErr := os.Readlink(target); rErr == nil && filepath.Clean(existing) == filepath.Clean(exePath) {
					return target, nil
				}
				if err := os.Remove(target); err != nil {
					lastErr = err
					continue
				}
			} else {
				lastErr = fmt.Errorf("%s already exists and is not a symlink", target)
				continue
			}
		}
		if err := os.Symlink(exePath, target); err != nil {
			lastErr = err
			continue
		}
		return target, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no writable CLI install directory found")
	}
	return "", lastErr
}

func installWindowsShim(exePath string, candidates []string) (string, error) {
	content := fmt.Sprintf("@echo off\r\n\"%s\" %%*\r\n", exePath)
	var lastErr error
	for _, target := range candidates {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			lastErr = err
			continue
		}
		if err := os.WriteFile(target, []byte(content), 0o755); err != nil {
			lastErr = err
			continue
		}
		return target, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no writable CLI install directory found")
	}
	return "", lastErr
}

// ParseGodeURL parses deep-link URLs of the form:
//   - gode://file/path/to/file.go:42:10
//   - gode://file/path/to/file.go:42
//   - gode://file/path/to/dir
//   - gode:///path/to/file.go:42:10
//   - gode://open?file=/path/to/file.go&line=42&col=10
//
// into (workspaceRoot, filePath, line, col, ok).
func ParseGodeURL(raw string) (dir, file string, line, col int, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(trimmed), "gode://") {
		return "", "", 0, 0, false
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "gode") {
		return "", "", 0, 0, false
	}

	var target string
	q := u.Query()
	switch strings.ToLower(u.Host) {
	case "file", "":
		target = u.Path
	case "open":
		if p := q.Get("file"); p != "" {
			target = p
		} else if p := q.Get("path"); p != "" {
			target = p
		} else {
			target = u.Path
		}
	default:
		// Support gode://<relative-or-drive>/... if host wasn't "file".
		target = "/" + u.Host + u.Path
	}

	if unescaped, err := url.PathUnescape(target); err == nil && unescaped != "" {
		target = unescaped
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", 0, 0, false
	}

	// Normalize Windows drive URLs like "/C:/Users/alice/main.go" -> "C:/Users/alice/main.go".
	if len(target) >= 3 && target[0] == '/' && isASCIILetter(target[1]) && target[2] == ':' {
		target = target[1:]
	}

	pathPart, ln, cl := splitFileLineCol(target)
	if ln == 0 {
		if qLine, err := strconv.Atoi(q.Get("line")); err == nil && qLine > 0 {
			ln = qLine
			cl = 1
			if qCol, err2 := strconv.Atoi(q.Get("col")); err2 == nil && qCol > 0 {
				cl = qCol
			}
		}
	}

	cleaned := filepath.Clean(pathPart)
	if info, err := os.Stat(cleaned); err == nil && info.IsDir() {
		return cleaned, "", 0, 0, true
	}
	return findWorkspaceRoot(filepath.Dir(cleaned)), cleaned, ln, cl, true
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// splitFileLineCol splits trailing :line[:col] from rawPath unless rawPath exists
// verbatim on disk, while preserving Windows drive prefixes (e.g. C:\...).
func splitFileLineCol(rawPath string) (path string, line, col int) {
	if _, err := os.Stat(rawPath); err == nil {
		return rawPath, 0, 0
	}
	minColonIdx := 0
	if len(rawPath) >= 2 && isASCIILetter(rawPath[0]) && rawPath[1] == ':' {
		minColonIdx = 2
	}

	lastColon := strings.LastIndexByte(rawPath, ':')
	if lastColon <= minColonIdx {
		return rawPath, 0, 0
	}
	lastNum, err := strconv.Atoi(rawPath[lastColon+1:])
	if err != nil || lastNum <= 0 {
		return rawPath, 0, 0
	}

	prefix := rawPath[:lastColon]
	prevColon := strings.LastIndexByte(prefix, ':')
	if prevColon > minColonIdx {
		if prevNum, err2 := strconv.Atoi(prefix[prevColon+1:]); err2 == nil && prevNum > 0 {
			return prefix[:prevColon], prevNum, lastNum
		}
	}
	return prefix, lastNum, 1
}

// resolveCLIArg supports:
//   - gode /path/to/repo
//   - gode /path/to/repo/main.go
//   - gode /path/to/repo/main.go:42
//   - gode /path/to/repo/main.go:42:10
//   - gode gode://file/path/to/repo/main.go:42:10
func resolveCLIArg(arg string) (rootDir, filePath string, line, col int) {
	if dir, file, ln, cl, ok := ParseGodeURL(arg); ok {
		return dir, file, ln, cl
	}

	pathPart := arg
	// Parse trailing :line[:col] only when the whole string doesn't exist verbatim on disk.
	if _, err := os.Stat(arg); err != nil {
		cand, ln, cl := splitFileLineCol(arg)
		if ln > 0 {
			if _, sErr := os.Stat(cand); sErr == nil {
				pathPart, line, col = cand, ln, cl
			}
		}
	}

	abs, err := filepath.Abs(pathPart)
	if err != nil {
		log.Fatalf("resolve target path: %v", err)
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return abs, "", 0, 0
	}
	return findWorkspaceRoot(filepath.Dir(abs)), abs, line, col
}

// filterLaunchArgs removes macOS LaunchServices process serial arguments (-psn_*)
// so double-clicking Gode.app never fails flag parsing.
func filterLaunchArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "-psn_") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// resolveDefaultGUIWorkspace chooses a safe initial workspace when Gode is
// launched without an explicit path argument. macOS Finder/Spotlight launches
// .app bundles with CWD="/", which would otherwise scan the entire root disk.
func resolveDefaultGUIWorkspace(cwd string, cfg config.Settings) string {
	ws := resolveDefaultGUIWorkspaces(cwd, cfg, nil)
	if len(ws) > 0 {
		return ws[0]
	}
	return ""
}

// shouldSkipWindowSessionPersist prevents ephemeral CLI invocations (--diff,
// `gode /tmp/foo`, or `cd /tmp/foo && gode` when a multi-window session is
// already saved) from overwriting the user's persisted open-windows list.
func shouldSkipWindowSessionPersist(isDiff, hasExplicitTarget, fromExplicitCWD bool, savedOpen []string) bool {
	if isDiff {
		return true
	}
	if (hasExplicitTarget || fromExplicitCWD) && len(savedOpen) > 0 {
		return true
	}
	return false
}

// resolveDefaultGUIWorkspaces determines the workspace window(s) to open when
// Gode is launched without an explicit path argument:
//  1. If launched from a specific project terminal directory (not / or $HOME),
//     open only that directory.
//  2. Otherwise (Finder / Dock / Spotlight launch), when RestoreLastWorkspace is
//     enabled and savedOpen contains valid directories from the previous session,
//     restore all of those windows in focus order.
//  3. Otherwise fall back to the first valid RecentWorkspaces entry or the
//     lightweight empty fallback workspace.
func resolveDefaultGUIWorkspaces(cwd string, cfg config.Settings, savedOpen []string) []string {
	ws, _ := resolveDefaultGUIWorkspacesWithSource(cwd, cfg, savedOpen)
	return ws
}

func resolveDefaultGUIWorkspacesWithSource(cwd string, cfg config.Settings, savedOpen []string) ([]string, bool) {
	home, _ := os.UserHomeDir()
	cleanHome := ""
	if home != "" {
		cleanHome = filepath.Clean(home)
	}
	isHome := func(dir string) bool {
		return cleanHome != "" && filepath.Clean(dir) == cleanHome
	}

	if cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil {
			clean := filepath.Clean(abs)
			if !config.IsUnsafeWorkspaceDir(clean) && !isHome(clean) {
				if info, err := os.Stat(clean); err == nil && info.IsDir() {
					return []string{clean}, true
				}
			}
		}
	}

	if cfg.RestoreLastWorkspace && len(savedOpen) > 0 {
		seen := make(map[string]bool, len(savedOpen))
		restored := make([]string, 0, len(savedOpen))
		for _, cand := range savedOpen {
			clean := filepath.Clean(cand)
			if config.IsUnsafeWorkspaceDir(clean) || isHome(clean) || seen[clean] {
				continue
			}
			if info, err := os.Stat(clean); err == nil && info.IsDir() {
				seen[clean] = true
				restored = append(restored, clean)
			}
		}
		if len(restored) > 0 {
			return restored, false
		}
	}

	if cfg.RestoreLastWorkspace {
		for _, cand := range cfg.RecentWorkspaces {
			clean := filepath.Clean(cand)
			if config.IsUnsafeWorkspaceDir(clean) || isHome(clean) {
				continue
			}
			if info, err := os.Stat(clean); err == nil && info.IsDir() {
				return []string{clean}, false
			}
		}
	}

	// Lightweight empty fallback workspace inside ~/.config/gode/workspace so
	// first-time Finder launches open immediately without scanning / or ~.
	fallback := filepath.Join(filepath.Dir(config.DefaultPath()), "workspace")
	if err := os.MkdirAll(fallback, 0o755); err == nil {
		return []string{fallback}, false
	}
	tmpFallback := filepath.Join(os.TempDir(), "gode-workspace")
	_ = os.MkdirAll(tmpFallback, 0o755)
	return []string{tmpFallback}, false
}

var workspaceRootMarkers = []string{
	"go.work",
	"go.mod",
	".git",
	"package.json",
	"Cargo.toml",
	"pyproject.toml",
	"pom.xml",
	"build.gradle",
	"build.gradle.kts",
	"CMakeLists.txt",
}

// FindWorkspaceRoot walks upward from dir to locate the nearest multi-language
// project root marker (go.work, go.mod, .git, package.json, Cargo.toml,
// pyproject.toml, pom.xml, build.gradle, build.gradle.kts, CMakeLists.txt).
func FindWorkspaceRoot(dir string) string {
	return findWorkspaceRoot(dir)
}

func findWorkspaceRoot(dir string) string {
	if root := nearestProjectRoot(dir); root != "" {
		return root
	}
	return dir
}

func nearestProjectRoot(dir string) string {
	cur := filepath.Clean(dir)
	for {
		for _, marker := range workspaceRootMarkers {
			if _, err := os.Stat(filepath.Join(cur, marker)); err == nil {
				return cur
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

type windowRuntime struct {
	previousServices sync.WaitGroup
	mu               sync.Mutex
	eng              *engine.Engine
	ipcSrv           *ipc.Server
	mcpReg           *mcpserver.WindowRegistry
	closed           bool
}

func (w *windowRuntime) beginClose() (*ipc.Server, *engine.Engine) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, nil
	}
	w.closed = true
	srv := w.ipcSrv
	w.ipcSrv = nil
	eng := w.eng
	w.eng = nil
	reg := w.mcpReg
	w.mu.Unlock()
	if srv != nil {
		srv.StopAccepting()
	}
	if reg != nil && eng != nil {
		reg.Unregister(eng)
	}
	return srv, eng
}

func (w *windowRuntime) close() {
	srv, eng := w.beginClose()
	if srv != nil {
		_ = srv.Close()
	}
	if eng != nil {
		_ = eng.Close()
	}
	if srv != nil || eng != nil {
		debug.FreeOSMemory()
	}
}

func (w *windowRuntime) rebindWorkspace(newEng *engine.Engine) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = newEng.Close()
		return
	}
	oldSrv := w.ipcSrv
	oldEng := w.eng
	if oldEng != nil && oldEng != newEng {
		w.previousServices.Add(1)
		go func() { defer w.previousServices.Done(); oldEng.DrainBackgroundServices() }()
	}
	w.ipcSrv = nil
	w.eng = newEng
	reg := w.mcpReg
	w.mu.Unlock()

	if reg != nil {
		reg.Replace(oldEng, newEng)
	}
	if oldSrv != nil {
		_ = oldSrv.Close()
	}
	if srv, err := ipc.Listen(newEng.RootDir(), newEng); err == nil {
		w.mu.Lock()
		if !w.closed {
			w.ipcSrv = srv
		} else {
			_ = srv.Close()
		}
		w.mu.Unlock()
	} else {
		log.Printf("ipc re-listen warning: %v", err)
	}
}

func initWindowRuntime(rootDir string, mcpReg *mcpserver.WindowRegistry) (*windowRuntime, string, error) {
	eng, err := engine.New(rootDir, "gui")
	if err != nil {
		return nil, "", err
	}
	cfg := config.Load(config.DefaultPath())
	eng.ConfigureLSPs(cfg.BuildLSPConfigsForWorkspace(rootDir))
	// Lazy LSP startup: language servers start strictly on demand when a document
	// of that language is opened, and auto-reap when idle with zero open tabs.
	eng.SetAutoStartLSP(true)

	mcpLabel := "MCP: off"
	ipcSrv, err := ipc.Listen(rootDir, eng)
	if err != nil {
		log.Printf("ipc listen warning: %v", err)
	} else {
		mcpLabel = "MCP: ready"
	}
	if mcpReg != nil {
		mcpReg.Register(eng)
	}
	return &windowRuntime{eng: eng, ipcSrv: ipcSrv, mcpReg: mcpReg}, mcpLabel, nil
}

const (
	shutdownCleanupTimeout = 2500 * time.Millisecond
	shutdownTaskTimeout    = 10 * time.Second
)

func runGUI(rootDir, initFile string, initLine, initCol int, extraWorkspaces []string, skipWindowSessionPersist bool) {
	// Finder delivers documents through AppKit. Gode already handled the CLI
	// arguments above; otherwise MyGo replays them as file events on startup,
	// including both operands of --diff.
	if runtime.GOOS == "darwin" {
		os.Args = os.Args[:1]
	}
	var rtMu sync.Mutex
	var cleanupWG, servicesWG sync.WaitGroup
	runtimes := map[*windowRuntime]bool{}
	var shuttingDown bool

	mcpReg := mcpserver.NewWindowRegistry()
	var mcpGW *mcpserver.Gateway
	if port := config.Load(config.DefaultPath()).EffectiveMCPPort(); port > 0 {
		gw, gwErr := mcpserver.StartGateway(mcpReg, port)
		if gwErr != nil {
			log.Printf("mcp http/sse gateway start warning: %v", gwErr)
		} else {
			mcpGW = gw
			if err := gw.PublishDiscoveryFile(""); err != nil {
				log.Printf("mcp gateway discovery write warning: %v", err)
			}
		}
	}

	registerRT := func(rt *windowRuntime) bool {
		rtMu.Lock()
		defer rtMu.Unlock()
		if shuttingDown {
			rt.close()
			return false
		}
		runtimes[rt] = true
		return true
	}
	closeRTAsync := func(rt *windowRuntime) {
		srv, eng := rt.beginClose()
		if eng == nil && srv == nil {
			return
		}
		cleanupWG.Add(1)
		servicesWG.Add(1)
		go func() {
			defer cleanupWG.Done()
			if eng != nil {
				eng.DrainBackgroundServices()
			}
			rt.previousServices.Wait()
			servicesWG.Done()
			if srv != nil {
				_ = srv.Close()
			}
			if eng != nil {
				_ = eng.Close()
			}
			debug.FreeOSMemory()
		}()
	}
	cleanupRT := func(rt *windowRuntime) {
		rtMu.Lock()
		if runtimes[rt] {
			delete(runtimes, rt)
			closeRTAsync(rt)
		}
		rtMu.Unlock()
	}
	cleanupAll := sync.OnceFunc(func() {
		rtMu.Lock()
		shuttingDown = true
		for rt := range runtimes {
			delete(runtimes, rt)
			closeRTAsync(rt)
		}
		rtMu.Unlock()
		if mcpGW != nil {
			_ = mcpGW.Close()
		}
		servicesDone := make(chan struct{})
		go func() { servicesWG.Wait(); close(servicesDone) }()
		select {
		case <-servicesDone:
		case <-time.After(shutdownTaskTimeout):
			log.Print("scheduled task shutdown timed out; unfinished runs will be recovered on next open")
			return
		}
		done := make(chan struct{})
		go func() {
			cleanupWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(shutdownCleanupTimeout):
			log.Printf("shutdown cleanup timed out after %v; exiting cleanly", shutdownCleanupTimeout)
		}
	})
	defer cleanupAll()

	// Graceful SIGINT / SIGTERM cleanup so Unix sockets never leak across any open window.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		godeui.MarkAppQuitting()
		cleanupAll()
		os.Exit(0)
	}()

	var openExtraWindow func(dir string)
	openWindow := func(dir, initialFile string) {
		rt, mcpLabel, err := initWindowRuntime(dir, mcpReg)
		if err != nil {
			log.Printf("open new window %q failed: %v", dir, err)
			return
		}
		eng := rt.eng // capture before signal handling gains access to the runtime
		if !registerRT(rt) {
			return
		}
		godeui.OpenWorkspaceWindow(eng, mcpLabel, godeui.RunOptions{
			InitialFile:       initialFile,
			MCPGateway:        mcpGW,
			OnWorkspaceSwitch: rt.rebindWorkspace,
			OnOpenNewWindow:   openExtraWindow,
			OnWindowClosed:    func() { cleanupRT(rt) },
			OnInstallCLI:      InstallCLI,
		})
	}
	openExtraWindow = func(dir string) {
		if !godeui.FocusExistingWindow(dir) {
			openWindow(dir, "")
		}
	}
	openDocument := func(path string) {
		openFinderItem(path, openExtraWindow, openWindow)
	}

	primaryRT, mcpLabel, err := initWindowRuntime(rootDir, mcpReg)
	if err != nil {
		log.Fatalf("init engine: %v", err)
	}
	primaryEng := primaryRT.eng
	if !registerRT(primaryRT) {
		return
	}
	if mcpGW != nil {
		mcpLabel = fmt.Sprintf("MCP :%d", mcpGW.Port())
	}

	diffL, diffR := PendingDiffFiles()
	opts := godeui.RunOptions{
		OnOpenDocument:           openDocument,
		InitialFile:              initFile,
		InitialLine:              initLine,
		InitialCol:               initCol,
		DiffLeft:                 diffL,
		DiffRight:                diffR,
		RestoreWorkspaces:        extraWorkspaces,
		SkipWindowSessionPersist: skipWindowSessionPersist,
		MCPGateway:               mcpGW,
		OnWorkspaceSwitch:        primaryRT.rebindWorkspace,
		OnOpenNewWindow:          openExtraWindow,
		OnWindowClosed:           func() { cleanupRT(primaryRT) },
		OnInstallCLI:             InstallCLI,
	}
	if err := godeui.RunWithOptions(primaryEng, mcpLabel, opts); err != nil {
		log.Fatal(err)
	}
}

func runMCP(rootDir string, forceHeadless, requireAttach bool) error {
	// MCP uses stdout for JSON-RPC framing; send all logs to stderr.
	log.SetOutput(os.Stderr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if requireAttach {
		return runAttachedMCP(ctx, rootDir, &mcp.StdioTransport{})
	}

	eng, err := engine.New(rootDir, "headless")
	if err != nil {
		return fmt.Errorf("init headless engine: %w", err)
	}
	defer eng.Close()

	// Restore any extra multi-root folders saved in this workspace's session so
	// standalone/headless MCP mode sees the same mounted projects as the GUI.
	if sess := config.LoadSession(rootDir); sess != nil {
		for _, extraDir := range sess.ExtraRoots {
			extraDir = strings.TrimSpace(extraDir)
			if extraDir == "" {
				continue
			}
			if info, statErr := os.Stat(extraDir); statErr == nil && info.IsDir() {
				_, _, _ = eng.AddWorkspaceRoot(extraDir)
			}
		}
	}

	cfg := config.Load(config.DefaultPath())
	eng.ConfigureLSPs(cfg.BuildLSPConfigsForWorkspace(rootDir))
	eng.SetAutoStartLSP(true)

	// Start matching workspace LSPs for headless fallback (skipped if we immediately attach to GUI).
	var svc engine.Service = eng
	if !forceHeadless {
		auto := ipc.NewAutoAttach(rootDir, eng)
		defer auto.Close()
		svc = auto
		if auto.Attached() {
			log.Printf("gode MCP attached to live GUI for %s", rootDir)
		} else {
			log.Printf("gode MCP running headless for %s (will auto-attach when GUI opens)", rootDir)
			go func() {
				lspCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
				defer cancel()
				eng.StartWorkspaceLSPs(lspCtx)
			}()
		}
	} else {
		lspCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		eng.StartWorkspaceLSPs(lspCtx)
		cancel()
		log.Printf("gode MCP running forced headless for %s", rootDir)
	}

	return mcpserver.New(svc).Run(ctx, &mcp.StdioTransport{})
}

func runAttachedMCP(ctx context.Context, rootDir string, transport mcp.Transport) error {
	client, err := ipc.DialAttached(ctx, rootDir)
	if err != nil {
		return fmt.Errorf("workspace engine for %s is unavailable: %w", rootDir, err)
	}
	defer client.Close()
	return mcpserver.New(client).Run(ctx, transport)
}
