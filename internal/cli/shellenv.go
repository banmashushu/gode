package cli

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	shellEnvBeginMarker  = "__GODE_ENV_BEGIN__"
	shellEnvEndMarker    = "__GODE_ENV_END__"
	shellEnvTimeout      = 6 * time.Second
	shellEnvProbeTimeout = 3500 * time.Millisecond
)

// transientShellVars are session-scoped shell variables that must never be
// imported from a subshell into the IDE process environment.
var transientShellVars = map[string]bool{
	"PWD":                  true,
	"OLDPWD":               true,
	"SHLVL":                true,
	"_":                    true,
	"PS1":                  true,
	"PS2":                  true,
	"PROMPT":               true,
	"RPROMPT":              true,
	"TERM":                 true,
	"TERM_PROGRAM":         true,
	"TERM_PROGRAM_VERSION": true,
	"TERM_SESSION_ID":      true,
	"ITERM_SESSION_ID":     true,
	"SECURITYSESSIONID":    true,
	"HOME":                 true,
	"USER":                 true,
	"LOGNAME":              true,
	"TMPDIR":               true,
	"SSH_AUTH_SOCK":        true,
}

// hydrateLoginShellEnv restores the user's interactive login-shell environment
// (PATH, GOROOT, GOPATH, GOPROXY, GOPRIVATE, JAVA_HOME, SDKMAN, nvm/bun, etc.)
// when Gode is launched as a macOS/Linux GUI bundle (Finder, Dock, Spotlight,
// `open gode.app`), where launchd provides only `/usr/bin:/bin:/usr/sbin:/sbin`.
func hydrateLoginShellEnv() {
	if runtime.GOOS == "windows" || flag.Lookup("test.v") != nil || os.Getenv("GODE_SKIP_SHELL_ENV") == "1" {
		return
	}
	if !shouldHydrateShellEnv(os.Getenv("PATH"), os.Getenv("XPC_SERVICE_NAME"), os.Getenv("TERM")) {
		return
	}

	shell := strings.TrimSpace(os.Getenv("SHELL"))
	if shell == "" {
		if runtime.GOOS == "darwin" {
			shell = "/bin/zsh"
		} else {
			shell = "/bin/sh"
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), shellEnvTimeout)
	defer cancel()

	captured := captureShellEnv(ctx, shell)
	applyCapturedShellEnv(captured, os.Getenv("PATH"), os.Getenv, os.Setenv)
}

func shouldHydrateShellEnv(pathEnv, xpcService, term string) bool {
	if runtime.GOOS == "darwin" && strings.HasPrefix(strings.TrimSpace(xpcService), "application.") {
		return true
	}
	if hasDeveloperPath(pathEnv) {
		return false
	}
	if strings.TrimSpace(term) == "" {
		return true
	}
	return true
}

func hasDeveloperPath(pathEnv string) bool {
	for _, dir := range filepath.SplitList(pathEnv) {
		clean := filepath.Clean(strings.TrimSpace(dir))
		switch clean {
		case "", ".", "/usr/bin", "/bin", "/usr/sbin", "/sbin", "/System/Cryptexes/App/usr/bin":
			continue
		default:
			return true
		}
	}
	return false
}

func captureShellEnv(ctx context.Context, shell string) map[string]string {
	// Prefer interactive login shell (-ilc) so ~/.zshrc / ~/.bashrc toolchain managers
	// (voidint/g, sdkman, nvm, volta, pyenv, cargo, mise, goenv, GOPATH/GOROOT/GOPRIVATE) are loaded.
	for _, flagArg := range []string{"-ilc", "-lc"} {
		if ctx.Err() != nil {
			return nil
		}
		parsed, timedOut := runShellEnvProbeWithStatus(ctx, shell, flagArg, "/usr/bin/env -0", true)
		if len(parsed) > 0 {
			return parsed
		}
		if timedOut || ctx.Err() != nil {
			// Shell startup itself timed out for this mode (e.g. heavy ~/.zshrc in -ilc);
			// move directly to the next lighter mode (-lc) instead of spending another
			// timeout window retrying the same flagArg with `env`.
			continue
		}
		if parsed, _ := runShellEnvProbeWithStatus(ctx, shell, flagArg, "env", false); len(parsed) > 0 {
			return parsed
		}
	}
	return nil
}

func runShellEnvProbe(ctx context.Context, shell, flagArg, envCmd string, nulDelim bool) map[string]string {
	parsed, _ := runShellEnvProbeWithStatus(ctx, shell, flagArg, envCmd, nulDelim)
	return parsed
}

func runShellEnvProbeWithStatus(ctx context.Context, shell, flagArg, envCmd string, nulDelim bool) (map[string]string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, shellEnvProbeTimeout)
	defer cancel()

	script := `printf '` + shellEnvBeginMarker + `'; ` + envCmd + `; printf '` + shellEnvEndMarker + `'`
	cmd := exec.CommandContext(probeCtx, shell, flagArg, script)
	cmd.Stdin = nil
	startInOwnProcessGroup(cmd)
	cmd.WaitDelay = 300 * time.Millisecond
	cmd.Cancel = func() error {
		killProcessGroup(cmd)
		return nil
	}
	out, _ := cmd.Output()
	killProcessGroup(cmd)
	return parseMarkedShellEnv(out, nulDelim), probeCtx.Err() != nil
}

func parseMarkedShellEnv(out []byte, nulDelim bool) map[string]string {
	start := bytes.Index(out, []byte(shellEnvBeginMarker))
	if start < 0 {
		return nil
	}
	rest := out[start+len(shellEnvBeginMarker):]
	end := bytes.Index(rest, []byte(shellEnvEndMarker))
	if end < 0 {
		return nil
	}
	payload := rest[:end]
	if len(payload) == 0 {
		return nil
	}

	var entries [][]byte
	if nulDelim {
		entries = bytes.Split(payload, []byte{0})
	} else {
		entries = bytes.Split(payload, []byte{'\n'})
	}

	envMap := make(map[string]string, len(entries))
	for _, raw := range entries {
		line := strings.TrimRight(string(raw), "\r")
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" || strings.ContainsAny(k, " \t\r\n") {
			continue
		}
		envMap[k] = v
	}
	if len(envMap) == 0 {
		return nil
	}
	return envMap
}

func applyCapturedShellEnv(captured map[string]string, currentPath string, getenv func(string) string, setenv func(string, string) error) {
	shellPath := captured["PATH"]
	if goroot := strings.TrimSpace(captured["GOROOT"]); goroot != "" {
		gorootBin := filepath.Join(goroot, "bin")
		if info, err := os.Stat(gorootBin); err == nil && info.IsDir() {
			if shellPath == "" {
				shellPath = gorootBin
			} else {
				shellPath = shellPath + string(filepath.ListSeparator) + gorootBin
			}
		}
	}
	mergedPath := mergeDeveloperPath(shellPath, currentPath)
	if mergedPath != "" {
		_ = setenv("PATH", mergedPath)
	}
	for k, v := range captured {
		if k == "PATH" || transientShellVars[k] {
			continue
		}
		if strings.HasPrefix(k, "XPC_") || strings.HasPrefix(k, "__CF") || strings.HasPrefix(k, "GODE_") {
			continue
		}
		if getenv(k) == "" {
			_ = setenv(k, v)
		}
	}
}

func compareNaturalPathDesc(a, b string) int {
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
				if len(na) > len(nb) {
					return -1
				}
				return 1
			}
			if na != nb {
				if na > nb {
					return -1
				}
				return 1
			}
			ia, ib = ja, jb
			continue
		}
		if a[ia] != b[ib] {
			if a[ia] > b[ib] {
				return -1
			}
			return 1
		}
		ia++
		ib++
	}
	if ia < len(a) {
		return -1
	}
	if ib < len(b) {
		return 1
	}
	return strings.Compare(b, a)
}

func mergeDeveloperPath(shellPath, currentPath string) string {
	var dirs []string
	appendUnique := func(raw string) {
		for _, d := range filepath.SplitList(raw) {
			d = strings.TrimSpace(d)
			if d == "" {
				continue
			}
			if !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}

	appendUnique(shellPath)
	appendUnique(currentPath)

	home, _ := os.UserHomeDir()
	var fallbacks []string
	if goroot := strings.TrimSpace(os.Getenv("GOROOT")); goroot != "" {
		fallbacks = append(fallbacks, filepath.Join(goroot, "bin"))
	}
	if gopath := strings.TrimSpace(os.Getenv("GOPATH")); gopath != "" {
		for _, gp := range filepath.SplitList(gopath) {
			if gp = strings.TrimSpace(gp); gp != "" {
				fallbacks = append(fallbacks, filepath.Join(gp, "bin"))
			}
		}
	}
	if home != "" {
		fallbacks = append(fallbacks,
			filepath.Join(home, ".g", "go", "bin"),
			filepath.Join(home, ".g", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, "go_path", "bin"),
			filepath.Join(home, "gopath", "bin"),
			filepath.Join(home, "sdk", "go", "bin"),
			filepath.Join(home, ".goenv", "shims"),
			filepath.Join(home, ".goenv", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".mise", "shims"),
			filepath.Join(home, ".asdf", "shims"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".volta", "bin"),
		)
	}
	fallbacks = append(fallbacks,
		"/opt/homebrew/bin",
		"/opt/homebrew/opt/go/bin",
		"/opt/homebrew/opt/go/libexec/bin",
		"/usr/local/go/bin",
		"/usr/local/opt/go/bin",
		"/usr/local/opt/go/libexec/bin",
		"/usr/local/bin",
	)

	var globPatterns []string
	if home != "" {
		globPatterns = append(globPatterns,
			filepath.Join(home, "sdk", "go*", "bin"),
			filepath.Join(home, ".local", "share", "mise", "installs", "go", "*", "bin"),
			filepath.Join(home, ".gvm", "gos", "go*", "bin"),
			filepath.Join(home, ".asdf", "installs", "golang", "*", "go", "bin"),
			filepath.Join(home, ".goenv", "versions", "*", "bin"),
		)
	}
	globPatterns = append(globPatterns,
		"/opt/homebrew/opt/go@*/bin",
		"/opt/homebrew/opt/go@*/libexec/bin",
		"/usr/local/opt/go@*/bin",
		"/usr/local/opt/go@*/libexec/bin",
	)
	for _, pat := range globPatterns {
		if matches, err := filepath.Glob(pat); err == nil && len(matches) > 0 {
			slices.SortFunc(matches, compareNaturalPathDesc)
			fallbacks = append(fallbacks, matches...)
		}
	}

	fallbacks = append(fallbacks,
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	)
	for _, d := range fallbacks {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			if !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}
	return strings.Join(dirs, string(filepath.ListSeparator))
}
