package dap

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// ProcessInfo describes a discovered local OS process that Delve can attach to.
type ProcessInfo struct {
	PID         int    `json:"pid"`
	PPID        int    `json:"ppid"`
	Name        string `json:"name"`
	Cmdline     string `json:"cmdline"`
	IsGo        bool   `json:"is_go,omitempty"`
	InWorkspace bool   `json:"in_workspace,omitempty"`
}

// DiscoverProcesses enumerates local running processes, classifies workspace and
// Go-binary candidates, filters out the current process and kernel/shell noise,
// and sorts results with priority: InWorkspace > IsGo > descending PID.
func DiscoverProcesses(ctx context.Context, workspaceDir string) ([]ProcessInfo, error) {
	if runtime.GOOS == "windows" {
		cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
			"Get-CimInstance Win32_Process | Select-Object ProcessId,ParentProcessId,Name,CommandLine | ConvertTo-Json -Compress")
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("discover windows processes: %w", err)
		}
		return parseWindowsProcessJSON(string(out), workspaceDir, os.Getpid()), nil
	}

	// Use `-ww` and `pid=,ppid=,args=` (without `comm=`) so neither macOS 16-char
	// `comm=` truncation nor Linux 80-column `args=` truncation corrupts process
	// names or paths containing spaces.
	cmd := exec.CommandContext(ctx, "ps", "-ww", "-axo", "pid=,ppid=,args=")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("discover processes: %w", err)
	}
	return parseUnixPSArgsOutput(string(out), workspaceDir, os.Getpid()), nil
}

// parseUnixPSArgsOutput parses the output of `ps -ww -axo pid=,ppid=,args=`,
// extracting full untruncated executable paths (including paths with spaces),
// excluding selfPID and kernel/shell noise, classifying Go/workspace processes,
// and sorting by InWorkspace > IsGo > descending PID.
func parseUnixPSArgsOutput(raw, workspaceDir string, selfPID int) []ProcessInfo {
	lines := strings.Split(raw, "\n")
	caseInsensitive := runtime.GOOS == "windows" || looksLikeWindowsPath(workspaceDir)
	wsCtx := newWorkspaceMatchContext(workspaceDir, caseInsensitive)
	procs := make([]ProcessInfo, 0, len(lines))
	for _, line := range lines {
		pid, ppid, args, ok := splitUnixPSArgsLine(line)
		if !ok {
			continue
		}
		execPath, argRest := extractUnixExecPath(args)
		name := baseProcessName(execPath)
		if shouldExcludeProcess(pid, ppid, name, execPath, execPath, args, selfPID) {
			continue
		}
		inWS, isGo := classifyProcessWithContext(name, execPath, argRest, wsCtx)
		procs = append(procs, ProcessInfo{
			PID:         pid,
			PPID:        ppid,
			Name:        name,
			Cmdline:     args,
			IsGo:        isGo,
			InWorkspace: inWS,
		})
	}
	sortProcesses(procs)
	return procs
}

// parseUnixPSOutput parses Unix `ps` output supporting both `ps -ww -axo pid=,ppid=,args=`
// and legacy `ps -axo pid=,ppid=,comm=,args=` formats, excluding selfPID and
// kernel/shell noise, classifying Go/workspace processes, and sorting by
// InWorkspace > IsGo > descending PID.
func parseUnixPSOutput(raw, workspaceDir string, selfPID int) []ProcessInfo {
	lines := strings.Split(raw, "\n")
	caseInsensitive := runtime.GOOS == "windows" || looksLikeWindowsPath(workspaceDir)
	wsCtx := newWorkspaceMatchContext(workspaceDir, caseInsensitive)
	procs := make([]ProcessInfo, 0, len(lines))
	for _, line := range lines {
		pid, ppid, comm, args, ok := splitUnixPSLine(line)
		if !ok {
			continue
		}
		execPath, argRest := extractUnixExecPath(args)
		name := baseProcessName(execPath)
		if name == "" {
			name = baseProcessName(comm)
		}
		if shouldExcludeProcess(pid, ppid, name, comm, execPath, args, selfPID) {
			continue
		}
		inWS, isGo := classifyProcessWithContext(name, execPath, argRest, wsCtx)
		procs = append(procs, ProcessInfo{
			PID:         pid,
			PPID:        ppid,
			Name:        name,
			Cmdline:     args,
			IsGo:        isGo,
			InWorkspace: inWS,
		})
	}
	sortProcesses(procs)
	return procs
}

// parseWindowsProcessJSON parses JSON output from PowerShell's
// `Get-CimInstance Win32_Process | Select-Object ProcessId,ParentProcessId,Name,CommandLine | ConvertTo-Json -Compress`,
// supporting both JSON array and single-object outputs.
func parseWindowsProcessJSON(raw, workspaceDir string, selfPID int) []ProcessInfo {
	trimmed := strings.TrimSpace(strings.TrimPrefix(raw, "\uFEFF"))
	if trimmed == "" {
		return nil
	}

	type winProc struct {
		ProcessID       int    `json:"ProcessId"`
		ParentProcessID int    `json:"ParentProcessId"`
		Name            string `json:"Name"`
		CommandLine     string `json:"CommandLine"`
	}

	var entries []winProc
	switch {
	case strings.HasPrefix(trimmed, "["):
		if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
			return nil
		}
	case strings.HasPrefix(trimmed, "{"):
		var single winProc
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil
		}
		entries = []winProc{single}
	default:
		return nil
	}

	wsCtx := newWorkspaceMatchContext(workspaceDir, true)
	procs := make([]ProcessInfo, 0, len(entries))
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		cmdline := strings.TrimSpace(e.CommandLine)
		if cmdline == "" {
			cmdline = name
		}
		execPath, argRest := extractWindowsExecPath(cmdline)
		if name == "" {
			name = baseProcessName(execPath)
		}
		if shouldExcludeProcess(e.ProcessID, e.ParentProcessID, name, name, execPath, cmdline, selfPID) {
			continue
		}
		inWS, isGo := classifyProcessWithContext(name, execPath, argRest, wsCtx)
		procs = append(procs, ProcessInfo{
			PID:         e.ProcessID,
			PPID:        e.ParentProcessID,
			Name:        name,
			Cmdline:     cmdline,
			IsGo:        isGo,
			InWorkspace: inWS,
		})
	}
	sortProcesses(procs)
	return procs
}

func splitUnixPSArgsLine(line string) (pid, ppid int, args string, ok bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return 0, 0, "", false
	}
	tok1, rest := cutWhitespaceToken(s)
	if tok1 == "" || rest == "" {
		return 0, 0, "", false
	}
	p, err := strconv.Atoi(tok1)
	if err != nil {
		return 0, 0, "", false
	}
	tok2, rest := cutWhitespaceToken(rest)
	if tok2 == "" || rest == "" {
		return 0, 0, "", false
	}
	pp, err := strconv.Atoi(tok2)
	if err != nil {
		return 0, 0, "", false
	}
	return p, pp, strings.TrimSpace(rest), true
}

func splitUnixPSLine(line string) (pid, ppid int, comm, args string, ok bool) {
	p, pp, rest, ok := splitUnixPSArgsLine(line)
	if !ok {
		return 0, 0, "", "", false
	}

	// Detect legacy `comm=,args=` layouts:
	// 1. macOS/Linux where `args` begins with `comm` on a token boundary (handles
	//    paths with spaces repeated in both `comm` and `args`).
	bestComm := ""
	bestArgs := ""
	for i := 0; i < len(rest); i++ {
		if rest[i] != ' ' && rest[i] != '\t' {
			continue
		}
		candComm := strings.TrimRight(rest[:i], " \t")
		candArgs := strings.TrimLeft(rest[i:], " \t")
		if candComm == "" || candArgs == "" {
			continue
		}
		if strings.HasPrefix(candArgs, candComm) &&
			(len(candArgs) == len(candComm) || candArgs[len(candComm)] == ' ' || candArgs[len(candComm)] == '\t') {
			bestComm = candComm
			bestArgs = candArgs
		}
	}
	if bestComm != "" {
		return p, pp, bestComm, bestArgs, true
	}

	cTok, aRest := cutWhitespaceToken(rest)
	if cTok == "" {
		return 0, 0, "", "", false
	}
	if aRest != "" {
		// 2. Linux kernel thread in `comm=,args=`: `kworker/0:1  [kworker/0:1]`
		if strings.HasPrefix(aRest, "[") && strings.HasSuffix(aRest, "]") {
			return p, pp, cTok, aRest, true
		}
		// 3. Linux `comm` (possibly truncated to 15 chars) followed by full-path `args`.
		if !strings.ContainsAny(cTok, "/\\") && strings.HasPrefix(aRest, "/") {
			argExec, _ := extractUnixExecPath(aRest)
			argBase := baseProcessName(argExec)
			if argBase != "" && strings.HasPrefix(strings.ToLower(argBase), strings.ToLower(cTok)) {
				return p, pp, cTok, aRest, true
			}
		}
	}

	// 4. Modern `pid=,ppid=,args=` format (no `comm` column).
	return p, pp, "", rest, true
}

func cutWhitespaceToken(s string) (token, rest string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	idx := strings.IndexAny(s, " \t")
	if idx < 0 {
		return s, ""
	}
	return s[:idx], strings.TrimLeft(s[idx:], " \t")
}

func baseProcessName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Preserve bracketed Linux kernel thread names as-is so noise filtering sees them.
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return s
	}
	if idx := strings.LastIndexAny(s, "/\\"); idx >= 0 && idx < len(s)-1 {
		return s[idx+1:]
	}
	return s
}

func extractExecToken(cmdline string) string {
	execPath, _ := extractUnixExecPath(cmdline)
	return execPath
}

func extractWindowsExecPath(cmdline string) (execPath, restArgs string) {
	s := strings.TrimSpace(cmdline)
	if s == "" {
		return "", ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		if end := strings.IndexByte(s[1:], quote); end >= 0 {
			return s[1 : 1+end], strings.TrimLeft(s[2+end:], " \t")
		}
		return strings.TrimLeft(s, string(quote)), ""
	}
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		return s[:idx], strings.TrimLeft(s[idx:], " \t")
	}
	return s, ""
}

// extractUnixExecPath splits a Unix `args=` command line into the executable path
// and remaining arguments, preserving spaces in macOS `.app` bundles and spaced
// absolute executable paths (e.g. `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome --type=renderer`
// or `/Users/foo/My Project/bin/server -port 8080`).
func extractUnixExecPath(cmdline string) (execPath, restArgs string) {
	s := strings.TrimSpace(cmdline)
	if s == "" {
		return "", ""
	}
	// Bracketed kernel thread names (e.g. [kworker/0:1]).
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return s, ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		if end := strings.IndexByte(s[1:], quote); end >= 0 {
			return s[1 : 1+end], strings.TrimLeft(s[2+end:], " \t")
		}
		return strings.TrimLeft(s, string(quote)), ""
	}
	firstSpace := strings.IndexAny(s, " \t")
	if firstSpace < 0 {
		return s, ""
	}
	if s[0] != '/' {
		return s[:firstSpace], strings.TrimLeft(s[firstSpace:], " \t")
	}

	// Collect token spans up to the first flag token (`-...`).
	type span struct{ start, end int }
	var spans []span
	limitIdx := len(s)
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		if len(spans) > 0 && s[start] == '-' {
			limitIdx = start
			break
		}
		spans = append(spans, span{start: start, end: i})
	}

	if len(spans) <= 1 {
		return s[:firstSpace], strings.TrimLeft(s[firstSpace:], " \t")
	}

	// 1. Fast filesystem probe: only runs when an absolute path has spaces before
	//    the first `-` flag. Check token 0 first (1 stat for normal commands like
	//    `/usr/bin/python3 /path/script.py`), then probe longer prefixes from
	//    longest down to shortest (capped to avoid excessive stats).
	if isExistingRegularFile(s[:spans[0].end]) {
		return s[:spans[0].end], strings.TrimLeft(s[spans[0].end:], " \t")
	}
	maxProbe := len(spans)
	if maxProbe > 10 {
		maxProbe = 10
	}
	for k := maxProbe - 1; k >= 1; k-- {
		cand := s[:spans[k].end]
		if isExistingRegularFile(cand) {
			return cand, strings.TrimLeft(s[spans[k].end:], " \t")
		}
	}

	// 2. Fallback heuristics when the binary is not present on local disk
	//    (e.g. unit tests or deleted/remote paths):
	//    a) macOS .app bundle paths (e.g. `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome`).
	prefixBeforeFlags := s[:limitIdx]
	if strings.Contains(prefixBeforeFlags, ".app/Contents/") {
		end := spans[0].end
		for k := 1; k < len(spans); k++ {
			tok := s[spans[k].start:spans[k].end]
			if strings.HasPrefix(tok, "/") {
				break
			}
			end = spans[k].end
		}
		return s[:end], strings.TrimLeft(s[end:], " \t")
	}

	//    b) Spaced non-.app absolute paths (e.g. `/Users/foo/My Project/bin/server -port 8080`).
	//       Only merge tokens that continue a path segment containing `/` (not starting
	//       with `/`, `./`, or `../`) when token 0 is not already a known interpreter/tool.
	tok0 := s[:spans[0].end]
	if !isKnownInterpreterOrLauncher(baseProcessName(tok0)) {
		lastSlashSpan := -1
		for k := 1; k < len(spans); k++ {
			tok := s[spans[k].start:spans[k].end]
			if strings.HasPrefix(tok, "/") {
				break
			}
			if strings.Contains(tok, "/") && !strings.HasPrefix(tok, "./") && !strings.HasPrefix(tok, "../") {
				lastSlashSpan = k
			}
		}
		if lastSlashSpan >= 1 {
			end := spans[lastSlashSpan].end
			return s[:end], strings.TrimLeft(s[end:], " \t")
		}
	}

	return s[:firstSpace], strings.TrimLeft(s[firstSpace:], " \t")
}

func isExistingRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func isKnownInterpreterOrLauncher(base string) bool {
	b := strings.TrimSuffix(strings.ToLower(strings.TrimLeft(strings.TrimSpace(base), "-")), ".exe")
	if isScriptInterpreter(b) {
		return true
	}
	switch b {
	case "go", "dlv", "env", "sudo", "sh", "bash", "zsh", "fish", "dash", "ksh", "csh", "tcsh", "awk", "sed", "java":
		return true
	default:
		return false
	}
}

func isScriptInterpreter(bareLower string) bool {
	switch bareLower {
	case "python", "python2", "python3", "node", "nodejs", "deno", "bun", "ruby", "perl", "php":
		return true
	}
	if strings.HasPrefix(bareLower, "python3.") || strings.HasPrefix(bareLower, "python2.") {
		return true
	}
	return false
}

func shouldExcludeProcess(pid, ppid int, name, rawComm, execPath, cmdline string, selfPID int) bool {
	if pid <= 0 || (selfPID > 0 && pid == selfPID) {
		return true
	}
	trimCmd := strings.TrimSpace(cmdline)
	trimComm := strings.TrimSpace(rawComm)
	// Linux kernel threads appear wrapped in square brackets, e.g. [kworker/0:1].
	if (strings.HasPrefix(trimCmd, "[") && strings.HasSuffix(trimCmd, "]")) ||
		(strings.HasPrefix(trimComm, "[") && strings.HasSuffix(trimComm, "]")) {
		return true
	}

	lowerName := strings.ToLower(strings.TrimLeft(strings.TrimSpace(name), "-"))
	bareName := strings.TrimSuffix(lowerName, ".exe")

	execBase := strings.ToLower(strings.TrimLeft(baseProcessName(execPath), "-"))
	bareExec := strings.TrimSuffix(execBase, ".exe")

	if isNoiseProcessName(bareName) || bareExec == "ps" {
		return true
	}
	if pid == 1 && (bareName == "launchd" || bareName == "init" || bareName == "systemd") {
		return true
	}
	if pid == 4 && bareName == "system" {
		return true
	}
	if selfPID > 0 && ppid == selfPID && strings.Contains(strings.ToLower(trimCmd), "win32_process") {
		return true
	}
	return false
}

func isNoiseProcessName(bareLower string) bool {
	switch bareLower {
	case "ps",
		"sh", "bash", "zsh", "fish", "dash", "csh", "tcsh", "ksh", "login",
		"cmd", "conhost", "powershell", "pwsh",
		"kernel_task", "system idle process":
		return true
	default:
		return false
	}
}

func looksLikeWindowsPath(p string) bool {
	p = strings.TrimSpace(p)
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return true
	}
	return strings.Contains(p, "\\")
}

func normSlash(s string, fold bool) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\\", "/")
	if fold {
		s = strings.ToLower(s)
	}
	return s
}

func cleanNormPath(s string, fold bool) string {
	n := normSlash(s, fold)
	if n == "" {
		return ""
	}
	// Preserve Windows drive prefix (`c:/...`) and Unix leading `/` cleanly.
	cleaned := path.Clean(n)
	if cleaned == "." {
		return ""
	}
	if len(cleaned) > 1 {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

func stripBinarySuffixes(name string) string {
	s := name
	lower := strings.ToLower(s)
	if strings.HasSuffix(lower, ".exe") {
		s = s[:len(s)-4]
		lower = lower[:len(lower)-4]
	}
	if strings.HasSuffix(lower, ".test") {
		s = s[:len(s)-5]
	}
	return s
}

type workspaceMatchContext struct {
	dirs            []string
	targets         map[string]bool
	caseInsensitive bool
}

func newWorkspaceMatchContext(workspaceDir string, caseInsensitive bool) workspaceMatchContext {
	ctx := workspaceMatchContext{
		caseInsensitive: caseInsensitive,
	}
	trimmed := strings.TrimSpace(workspaceDir)
	if trimmed == "" || trimmed == "." {
		return ctx
	}

	addDir := func(d string) {
		norm := cleanNormPath(d, caseInsensitive)
		if norm == "" || norm == "/" {
			return
		}
		for _, existing := range ctx.dirs {
			if existing == norm {
				return
			}
		}
		ctx.dirs = append(ctx.dirs, norm)
	}
	addTarget := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || t == "." || t == "/" {
			return
		}
		if caseInsensitive {
			t = strings.ToLower(t)
		}
		if ctx.targets == nil {
			ctx.targets = make(map[string]bool)
		}
		ctx.targets[t] = true
	}

	addDir(trimmed)
	if resolved, err := filepath.EvalSymlinks(trimmed); err == nil && resolved != "" {
		addDir(resolved)
	}

	if len(ctx.dirs) > 0 {
		addTarget(baseProcessName(ctx.dirs[0]))
	}

	// Best-effort inspect go.mod module basename and cmd/<binary> subdirectories
	// when workspaceDir exists on disk so Go build/test cache binaries match accurately.
	if info, err := os.Stat(trimmed); err == nil && info.IsDir() {
		if modBase := readGoModBasename(filepath.Join(trimmed, "go.mod")); modBase != "" {
			addTarget(modBase)
		}
		if entries, err := os.ReadDir(filepath.Join(trimmed, "cmd")); err == nil {
			for _, ent := range entries {
				if ent.IsDir() && !strings.HasPrefix(ent.Name(), ".") {
					addTarget(ent.Name())
				}
			}
		}
	}

	return ctx
}

func readGoModBasename(goModPath string) string {
	f, err := os.Open(goModPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			mod := strings.TrimSpace(rest)
			if idx := strings.Index(mod, "//"); idx >= 0 {
				mod = strings.TrimSpace(mod[:idx])
			}
			mod = strings.Trim(mod, `"'`)
			if mod != "" {
				return baseProcessName(mod)
			}
			return ""
		}
	}
	return ""
}

func (w workspaceMatchContext) containsPath(rawPath string) bool {
	if len(w.dirs) == 0 {
		return false
	}
	norm := cleanNormPath(rawPath, w.caseInsensitive)
	if norm == "" {
		return false
	}
	for _, dir := range w.dirs {
		if isExecutableInDir(norm, dir) {
			return true
		}
	}
	// Resolve symlinks on the candidate path (e.g. `/var/...` vs `/private/var/...`)
	// when it exists locally on disk.
	if strings.HasPrefix(rawPath, "/") {
		if resolved, err := filepath.EvalSymlinks(rawPath); err == nil && resolved != "" {
			resNorm := cleanNormPath(resolved, w.caseInsensitive)
			for _, dir := range w.dirs {
				if isExecutableInDir(resNorm, dir) {
					return true
				}
			}
		}
	}
	return false
}

func (w workspaceMatchContext) matchesTarget(stem string) bool {
	if len(w.targets) == 0 || stem == "" {
		return false
	}
	if w.caseInsensitive {
		stem = strings.ToLower(stem)
	}
	return w.targets[stem]
}

func classifyProcessWithContext(name, execPath, argRest string, wsCtx workspaceMatchContext) (inWorkspace, isGo bool) {
	execNorm := normSlash(execPath, wsCtx.caseInsensitive)
	execBase := baseProcessName(execNorm)

	nameNorm := strings.TrimSpace(name)
	if wsCtx.caseInsensitive {
		nameNorm = strings.ToLower(nameNorm)
	}
	nameStem := stripBinarySuffixes(nameNorm)
	execStem := stripBinarySuffixes(execBase)

	execLower := strings.ToLower(execNorm)
	nameLower := strings.ToLower(strings.TrimSpace(name))
	execBaseLower := strings.ToLower(execBase)
	bareExec := strings.TrimSuffix(strings.TrimLeft(execBaseLower, "-"), ".exe")
	bareName := strings.TrimSuffix(strings.TrimLeft(nameLower, "-"), ".exe")
	argRestLower := strings.ToLower(argRest)

	execInWS := wsCtx.containsPath(execPath)

	isGoBuildCache := strings.Contains(execLower, "go-build")
	isDebugBin := strings.Contains(execBaseLower, "__debug_bin") || strings.Contains(nameLower, "__debug_bin")
	isGoTestBin := strings.HasSuffix(strings.TrimSuffix(nameLower, ".exe"), ".test") ||
		strings.HasSuffix(strings.TrimSuffix(execBaseLower, ".exe"), ".test")
	hasTestFlag := strings.HasPrefix(argRestLower, "-test.") || strings.Contains(argRestLower, " -test.")

	// Strict InWorkspace classification:
	// 1. Executable path itself is strictly inside workspaceDir (raw or EvalSymlinks).
	// 2. Go build/test cache binary (`go-build`, `__debug_bin`, `*.test`) whose
	//    binary stem matches a workspace target (dir basename, go.mod module, cmd/*).
	// 3. `go run` / `go test` explicitly targeting a path inside workspaceDir.
	// 4. Script runtime (`python`, `node`, etc.) whose direct positional entrypoint
	//    script argument (not a flag value) is inside workspaceDir.
	// Never match workspaceDir inside arbitrary flags (e.g. `claude --append-system-prompt ".../harbor..."`).
	if len(wsCtx.dirs) > 0 {
		switch {
		case execInWS:
			inWorkspace = true
		case (isGoBuildCache || isDebugBin || isGoTestBin) &&
			(wsCtx.matchesTarget(execStem) || wsCtx.matchesTarget(nameStem)):
			inWorkspace = true
		case bareExec == "go" && goInvocationTargetsWorkspace(argRest, wsCtx):
			inWorkspace = true
		case isScriptInterpreter(bareExec) || isScriptInterpreter(bareName):
			if target := extractInterpreterScriptArg(argRest); target != "" && wsCtx.containsPath(target) {
				inWorkspace = true
			}
		}
	}

	switch {
	case isGoBuildCache:
		isGo = true
	case isDebugBin:
		isGo = true
	case isGoTestBin || hasTestFlag:
		isGo = true
	case bareName == "dlv" || bareExec == "dlv":
		isGo = true
	case execInWS && !hasScriptExtension(execLower):
		isGo = true
	case isInGoPathBin(execNorm, "", wsCtx.caseInsensitive):
		isGo = true
	}

	return inWorkspace, isGo
}

// splitArgTokens splits a command's argument tail on whitespace while preserving
// quoted substrings. Backslashes are kept verbatim so Windows paths remain intact.
func splitArgTokens(s string) []string {
	var tokens []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		var b strings.Builder
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			if s[i] == '"' || s[i] == '\'' {
				q := s[i]
				i++
				for i < len(s) && s[i] != q {
					b.WriteByte(s[i])
					i++
				}
				if i < len(s) && s[i] == q {
					i++
				}
				continue
			}
			b.WriteByte(s[i])
			i++
		}
		if b.Len() > 0 {
			tokens = append(tokens, b.String())
		}
	}
	return tokens
}

// extractInterpreterScriptArg returns the first direct positional script path
// passed to a script interpreter (e.g. `python3 /ws/seed.py` or `node /ws/server.js`),
// returning "" when the interpreter runs inline code (`-c`, `-e`, `--eval`, `-m`, `-p`)
// or has no positional script path.
func extractInterpreterScriptArg(argRest string) string {
	toks := splitArgTokens(argRest)
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		if tok == "--" {
			if i+1 < len(toks) {
				return toks[i+1]
			}
			return ""
		}
		if strings.HasPrefix(tok, "-") {
			switch tok {
			case "-c", "-e", "--eval", "-p", "--print", "-m":
				// Inline code or module execution, not a workspace script file path.
				return ""
			case "-r", "--require", "--import", "--loader", "--conditions", "-W", "-X", "-I", "-C":
				// Value-taking interpreter option: skip its argument.
				i++
				continue
			}
			if strings.HasPrefix(tok, "--eval=") || strings.HasPrefix(tok, "--print=") {
				return ""
			}
			continue
		}
		return tok
	}
	return ""
}

func goInvocationTargetsWorkspace(argRest string, wsCtx workspaceMatchContext) bool {
	toks := splitArgTokens(argRest)
	if len(toks) < 2 {
		return false
	}
	sub := toks[0]
	if sub != "run" && sub != "test" {
		return false
	}
	for i := 1; i < len(toks); i++ {
		tok := toks[i]
		if tok == "--" {
			break
		}
		if tok == "-C" && i+1 < len(toks) {
			if wsCtx.containsPath(toks[i+1]) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(tok, "-C=") {
			if wsCtx.containsPath(strings.TrimPrefix(tok, "-C=")) {
				return true
			}
			continue
		}
		if strings.HasPrefix(tok, "-") {
			switch tok {
			case "-tags", "-o", "-exec", "-run", "-bench", "-benchtime", "-count",
				"-timeout", "-coverprofile", "-cpuprofile", "-memprofile", "-mod",
				"-gcflags", "-ldflags", "-asmflags", "-modfile":
				i++
			}
			continue
		}
		if wsCtx.containsPath(tok) {
			return true
		}
	}
	return false
}

func isExecutableInDir(execPath, wsClean string) bool {
	if execPath == "" || wsClean == "" {
		return false
	}
	return execPath == wsClean || strings.HasPrefix(execPath, wsClean+"/")
}

func hasScriptExtension(execLower string) bool {
	for _, ext := range []string{".sh", ".bash", ".zsh", ".py", ".js", ".mjs", ".cjs", ".ts", ".rb", ".pl", ".php", ".bat", ".cmd", ".ps1"} {
		if strings.HasSuffix(execLower, ext) {
			return true
		}
	}
	return false
}

func isInGoPathBin(execNorm, commNorm string, caseInsensitive bool) bool {
	check := func(p string) bool {
		if p == "" {
			return false
		}
		lower := strings.ToLower(p)
		base := strings.TrimSuffix(strings.ToLower(baseProcessName(p)), ".exe")
		if base == "go" || base == "gofmt" {
			return false
		}
		// Check explicit GOPATH/bin and GOBIN environment directories.
		if gobin := strings.TrimSpace(os.Getenv("GOBIN")); gobin != "" {
			dir := strings.TrimRight(normSlash(gobin, caseInsensitive), "/")
			if dir != "" && strings.HasPrefix(p, dir+"/") {
				return true
			}
		}
		if gopath := strings.TrimSpace(os.Getenv("GOPATH")); gopath != "" {
			for _, gp := range filepath.SplitList(gopath) {
				gp = strings.TrimSpace(gp)
				if gp == "" {
					continue
				}
				dir := strings.TrimRight(normSlash(gp, caseInsensitive), "/") + "/bin"
				if strings.HasPrefix(p, dir+"/") {
					return true
				}
			}
		}
		// Heuristic for standard GOPATH/bin paths (excluding common GOROOT installations).
		if strings.Contains(lower, "/go/bin/") || strings.Contains(lower, "/gopath/bin/") {
			if strings.HasPrefix(lower, "/usr/local/go/bin/") ||
				strings.HasPrefix(lower, "/usr/lib/go/bin/") ||
				strings.Contains(lower, "/opt/homebrew/opt/go/") ||
				strings.Contains(lower, "/cellar/go/") ||
				strings.Contains(lower, "/program files/go/bin/") {
				return false
			}
			return true
		}
		return false
	}
	return check(execNorm) || check(commNorm)
}

func sortProcesses(procs []ProcessInfo) {
	sort.Slice(procs, func(i, j int) bool {
		if procs[i].InWorkspace != procs[j].InWorkspace {
			return procs[i].InWorkspace
		}
		if procs[i].IsGo != procs[j].IsGo {
			return procs[i].IsGo
		}
		return procs[i].PID > procs[j].PID
	})
}
