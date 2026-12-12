package gotools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TestRequest configures a structured `go test -json` run.
type TestRequest struct {
	Root        string       `json:"root,omitempty"`         // optional workspace root alias or path (multi-root)
	Package     string       `json:"package,omitempty"`      // default "./..."
	Run         string       `json:"run,omitempty"`          // -run regex
	Race        bool         `json:"race,omitempty"`         // -race
	Coverage    bool         `json:"coverage,omitempty"`     // -coverprofile
	ModReadonly bool         `json:"mod_readonly,omitempty"` // -mod=readonly
	OnLine      func(string) `json:"-"`                      // optional live streaming callback
}

// TestCaseResult is the structured result of one Go test.
type TestCaseResult struct {
	Package string  `json:"package"`
	Name    string  `json:"name"`
	Status  string  `json:"status"` // "pass", "fail", "skip"
	Elapsed float64 `json:"elapsed_sec"`
	Output  string  `json:"output,omitempty"`
}

// TestReport summarizes a `go test -json` execution.
type TestReport struct {
	Passed      int                     `json:"passed"`
	Failed      int                     `json:"failed"`
	Skipped     int                     `json:"skipped"`
	BuildErr    string                  `json:"build_error,omitempty"`
	Cases       []TestCaseResult        `json:"cases"`
	Coverage    map[string]map[int]bool `json:"coverage,omitempty"`     // file suffix/path -> 1-based line -> covered
	CoveragePct float64                 `json:"coverage_pct,omitempty"` // overall statement coverage %
}

type goTestEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Elapsed float64 `json:"Elapsed"`
	Output  string  `json:"Output"`
}

// RunTests executes `go test -json` and returns structured pass/fail results.
func RunTests(ctx context.Context, rootDir string, req TestRequest) (*TestReport, error) {
	pkg := strings.TrimSpace(req.Package)
	if pkg == "" {
		pkg = "./..."
	}
	if strings.HasPrefix(pkg, "-") {
		return nil, fmt.Errorf("invalid go package pattern %q", pkg)
	}
	args := []string{"test", "-json", "-count=1"}
	if req.ModReadonly {
		args = append(args, "-mod=readonly")
	}
	if req.Race {
		args = append(args, "-race")
	}
	if strings.TrimSpace(req.Run) != "" {
		args = append(args, "-run", req.Run)
	}
	var coverFile string
	if req.Coverage {
		if tmpDir, err := os.MkdirTemp("", "gode-cov-*"); err == nil {
			defer os.RemoveAll(tmpDir)
			coverFile = filepath.Join(tmpDir, "cover.out")
			args = append(args, "-coverprofile="+coverFile)
		}
	}
	args = append(args, pkg)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = rootDir
	cmd.Env = os.Environ()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	report := &TestReport{}
	type key struct{ pkg, test string }
	outputs := make(map[key]*strings.Builder)
	order := make([]key, 0)
	seen := make(map[key]bool)
	results := make(map[key]*TestCaseResult)
	var pkgErrs strings.Builder

	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			if line != "" {
				pkgErrs.WriteString(line + "\n")
				if req.OnLine != nil {
					req.OnLine(line)
				}
			}
			continue
		}
		var ev goTestEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if req.OnLine != nil && ev.Action == "output" {
			if trimmed := strings.TrimRight(ev.Output, "\r\n"); trimmed != "" {
				req.OnLine(trimmed)
			}
		}
		if ev.Test == "" {
			if ev.Action == "output" && (strings.Contains(ev.Output, "FAIL") || strings.Contains(ev.Output, "build failed") || strings.Contains(ev.Output, "# ")) {
				pkgErrs.WriteString(ev.Output)
			}
			continue
		}
		k := key{pkg: ev.Package, test: ev.Test}
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
			outputs[k] = &strings.Builder{}
		}
		switch ev.Action {
		case "output":
			outputs[k].WriteString(ev.Output)
		case "pass", "fail", "skip":
			results[k] = &TestCaseResult{
				Package: ev.Package,
				Name:    ev.Test,
				Status:  ev.Action,
				Elapsed: ev.Elapsed,
			}
		}
	}
	if err := sc.Err(); err != nil {
		pkgErrs.WriteString(fmt.Sprintf("test output scan truncated: %v\n", err))
		_, _ = io.Copy(io.Discard, stdoutPipe)
	}
	_ = cmd.Wait()

	if coverFile != "" {
		if data, rErr := os.ReadFile(coverFile); rErr == nil {
			covMap, pct := ParseCoverProfile(string(data))
			report.Coverage = covMap
			report.CoveragePct = pct
		}
	}

	for _, k := range order {
		tc, ok := results[k]
		if !ok {
			continue
		}
		switch tc.Status {
		case "pass":
			report.Passed++
		case "fail":
			report.Failed++
			tc.Output = strings.TrimSpace(outputs[k].String())
		case "skip":
			report.Skipped++
		}
		report.Cases = append(report.Cases, *tc)
	}

	errText := strings.TrimSpace(stderr.String())
	if pkgErrs.Len() > 0 {
		if errText != "" {
			errText += "\n"
		}
		errText += strings.TrimSpace(pkgErrs.String())
	}
	if errText != "" && report.Passed == 0 && report.Failed == 0 {
		report.BuildErr = errText
	}
	return report, nil
}

// ParseCoverProfile parses Go's standard `-coverprofile` output into a per-file
// 1-based line coverage map (`file -> line -> covered`) and total statement percentage.
func ParseCoverProfile(raw string) (map[string]map[int]bool, float64) {
	files := make(map[string]map[int]bool)
	var totalStmts, coveredStmts int
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		stmts, err1 := strconv.Atoi(fields[1])
		count, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			continue
		}
		colon := strings.LastIndexByte(fields[0], ':')
		if colon <= 0 {
			continue
		}
		fileRef := fields[0][:colon]
		span := fields[0][colon+1:]
		parts := strings.SplitN(span, ",", 2)
		if len(parts) != 2 {
			continue
		}
		sLine, _ := strconv.Atoi(strings.SplitN(parts[0], ".", 2)[0])
		eLine, _ := strconv.Atoi(strings.SplitN(parts[1], ".", 2)[0])
		if sLine <= 0 || eLine < sLine {
			continue
		}
		totalStmts += stmts
		covered := count > 0
		if covered {
			coveredStmts += stmts
		}
		m, ok := files[fileRef]
		if !ok {
			m = make(map[int]bool)
			files[fileRef] = m
		}
		for ln := sLine; ln <= eLine; ln++ {
			if covered {
				m[ln] = true
			} else if _, exists := m[ln]; !exists {
				m[ln] = false
			}
		}
	}
	var pct float64
	if totalStmts > 0 {
		pct = float64(coveredStmts) * 100.0 / float64(totalStmts)
	}
	return files, pct
}

// ProfileRequest configures a CPU or Memory pprof capture.
type ProfileRequest struct {
	Root        string `json:"root,omitempty"`       // optional workspace root alias or path (multi-root)
	Kind        string `json:"kind,omitempty"`       // "cpu" (default) or "mem"
	Package     string `json:"package,omitempty"`    // Go package to benchmark, default "."
	Bench       string `json:"bench,omitempty"`      // -bench regex, default "."
	BenchTime   string `json:"bench_time,omitempty"` // e.g. "1s" (default "500ms")
	URL         string `json:"url,omitempty"`        // Optional live pprof URL instead of running benchmarks
	Label       string `json:"label,omitempty"`      // Optional snapshot label
	ModReadonly bool   `json:"mod_readonly,omitempty"`
}

// ProfileEntry represents one row of `go tool pprof -top -lines`.
type ProfileEntry struct {
	Flat     string `json:"flat"`
	FlatPct  string `json:"flat_pct"`
	SumPct   string `json:"sum_pct"`
	Cum      string `json:"cum"`
	CumPct   string `json:"cum_pct"`
	Function string `json:"function"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
}

// ProfileReport holds structured pprof Top-N hotspot results and optional flamegraph data.
type ProfileReport struct {
	ID              string         `json:"id,omitempty"`
	Label           string         `json:"label,omitempty"`
	Kind            string         `json:"kind"`
	Target          string         `json:"target"`
	ProfilePath     string         `json:"profile_path,omitempty"` // persisted .prof path on disk
	CapturedAt      time.Time      `json:"captured_at,omitempty"`
	Summary         string         `json:"summary"`
	Top             []ProfileEntry `json:"top"`
	FlameRoot       *FlameNode     `json:"flame_root,omitempty"`
	FlameSampleType string         `json:"flame_sample_type,omitempty"`
	FlameSampleUnit string         `json:"flame_sample_unit,omitempty"`
	Raw             string         `json:"raw,omitempty"`
}

const maxProfileSnapshots = 10

var profileSnapshotMu sync.Mutex

func profileSnapshotDir(rootDir string) string {
	key := strings.TrimSpace(rootDir)
	if key == "" {
		key = "."
	}
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	key = filepath.Clean(key)
	sum := sha256.Sum256([]byte(key))
	hash8 := fmt.Sprintf("%x", sum[:4])
	return filepath.Join(os.TempDir(), "gode-pprof-snapshots", hash8)
}

func sanitizeProfileKind(kind string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(kind)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "profile"
	}
	return b.String()
}

func allocateProfileSnapshotPath(rootDir, kind string, now time.Time) (string, error) {
	profileSnapshotMu.Lock()
	defer profileSnapshotMu.Unlock()

	dir := profileSnapshotDir(rootDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	safeKind := sanitizeProfileKind(kind)
	ts := now.UTC().Format("20060102-150405.000000000")
	base := fmt.Sprintf("%s-%s.prof", ts, safeKind)
	candidate := filepath.Join(dir, base)
	for i := 1; ; i++ {
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate, nil
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s-%d-%s.prof", ts, i, safeKind))
	}
}

func pruneProfileSnapshots(dir string, maxKeep int) {
	if maxKeep <= 0 {
		return
	}
	profileSnapshotMu.Lock()
	defer profileSnapshotMu.Unlock()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type snapFile struct {
		path    string
		name    string
		modTime time.Time
	}
	var files []snapFile
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".prof") {
			continue
		}
		// Skip pinned snapshots (either ".pinned.prof" or a "<file>.pin" sidecar marker).
		if strings.HasSuffix(name, ".pinned.prof") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if _, pinErr := os.Stat(fullPath + ".pin"); pinErr == nil {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		files = append(files, snapFile{
			path:    fullPath,
			name:    name,
			modTime: info.ModTime(),
		})
	}
	if len(files) <= maxKeep {
		return
	}
	// Sort newest first; break ties by filename descending (timestamp prefix).
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.After(files[j].modTime)
		}
		return files[i].name > files[j].name
	})
	for _, f := range files[maxKeep:] {
		_ = os.Remove(f.path)
	}
}

// RunProfile captures a pprof profile (via `go test -bench` or live URL), persists the
// `.prof` snapshot in the per-workspace cache, parses Top-N hotspots, and builds the
// best-effort flamegraph tree.
func RunProfile(ctx context.Context, rootDir string, req ProfileRequest) (*ProfileReport, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = "cpu"
	}

	var pprofSource string
	var target string

	if strings.TrimSpace(req.URL) != "" {
		origURL := strings.TrimSpace(req.URL)
		if strings.HasPrefix(origURL, "-") {
			return nil, fmt.Errorf("invalid profile source %q", origURL)
		}
		target = origURL
		pprofSource = origURL

		// Best-effort persist fetched profile locally so diff/flamegraph reuse one capture.
		if profFile, err := allocateProfileSnapshotPath(rootDir, kind, time.Now()); err == nil {
			saveCmd := exec.CommandContext(ctx, "go", "tool", "pprof", "-proto", "-output="+profFile, origURL)
			saveCmd.Dir = rootDir
			saveCmd.Env = os.Environ()
			if saveErr := saveCmd.Run(); saveErr == nil {
				if info, statErr := os.Stat(profFile); statErr == nil && info.Size() > 0 {
					pprofSource = profFile
					pruneProfileSnapshots(filepath.Dir(profFile), maxProfileSnapshots)
				} else {
					_ = os.Remove(profFile)
				}
			} else {
				_ = os.Remove(profFile)
			}
		}
	} else {
		switch kind {
		case "cpu", "mem", "heap", "goroutine", "block", "mutex":
		default:
			return nil, fmt.Errorf("unsupported profile kind %q", kind)
		}
		pkg := strings.TrimSpace(req.Package)
		if pkg == "" {
			pkg = "."
		}
		if strings.HasPrefix(pkg, "-") {
			return nil, fmt.Errorf("invalid go package pattern %q", pkg)
		}
		bench := strings.TrimSpace(req.Bench)
		if bench == "" {
			bench = "."
		}
		benchTime := strings.TrimSpace(req.BenchTime)
		if benchTime == "" {
			benchTime = "500ms"
		}

		profFile, err := allocateProfileSnapshotPath(rootDir, kind, time.Now())
		if err != nil {
			return nil, err
		}

		args := []string{"test"}
		if req.ModReadonly {
			args = append(args, "-mod=readonly")
		}
		switch kind {
		case "mem", "heap":
			args = append(args, "-run=^$", "-bench="+bench, "-benchtime="+benchTime, "-memprofile="+profFile)
		case "goroutine", "block":
			// Real Go goroutine/blocking contention profile across tests & benchmarks!
			args = append(args, "-blockprofile="+profFile, "-blockprofilerate=1")
		case "mutex":
			args = append(args, "-mutexprofile="+profFile, "-mutexprofilefraction=1")
		default:
			args = append(args, "-run=^$", "-bench="+bench, "-benchtime="+benchTime, "-cpuprofile="+profFile)
		}
		args = append(args, pkg)

		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = rootDir
		cmd.Env = os.Environ()
		out, err := cmd.CombinedOutput()
		if err != nil {
			_ = os.Remove(profFile)
			return nil, fmt.Errorf("profile run failed: %v\n%s", err, strings.TrimSpace(string(out)))
		}
		if info, statErr := os.Stat(profFile); statErr != nil || info.Size() == 0 {
			_ = os.Remove(profFile)
			return nil, fmt.Errorf("no profile samples generated for %q in %s\n%s", kind, pkg, strings.TrimSpace(string(out)))
		}
		pruneProfileSnapshots(filepath.Dir(profFile), maxProfileSnapshots)
		pprofSource = profFile
		target = profFile
	}

	pprofCmd := exec.CommandContext(ctx, "go", "tool", "pprof", "-top", "-lines", "-nodecount=25", pprofSource)
	pprofCmd.Dir = rootDir
	pprofOut, err := pprofCmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go tool pprof failed: %v\n%s", err, strings.TrimSpace(string(pprofOut)))
	}

	raw := string(pprofOut)
	report := &ProfileReport{
		ID:          filepath.Base(pprofSource),
		Label:       strings.TrimSpace(req.Label),
		Kind:        kind,
		Target:      target,
		ProfilePath: pprofSource,
		CapturedAt:  time.Now(),
		Raw:         raw,
	}

	var summaryLines []string
	inTable := false
	for _, line := range strings.Split(raw, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if strings.HasPrefix(trim, "flat ") && strings.Contains(trim, "cum%") {
			inTable = true
			continue
		}
		if !inTable {
			summaryLines = append(summaryLines, trim)
			continue
		}
		if entry, ok := parsePprofTopLine(trim); ok {
			report.Top = append(report.Top, entry)
		}
	}
	report.Summary = strings.Join(summaryLines, " | ")

	// Best-effort flamegraph generation: keep Top-N results intact if `-raw` fails.
	if fg, fgErr := BuildFlamegraph(ctx, rootDir, pprofSource); fgErr == nil && fg != nil {
		report.FlameRoot = fg.Root
		report.FlameSampleType = fg.SampleType
		report.FlameSampleUnit = fg.SampleUnit
	}
	return report, nil
}

// parsePprofTopLine parses one row of `go tool pprof -top -lines` preserving
// exact whitespace inside the trailing function + file:line column.
func parsePprofTopLine(trim string) (ProfileEntry, bool) {
	var cols [5]string
	rest := trim
	for i := 0; i < 5; i++ {
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return ProfileEntry{}, false
		}
		idx := strings.IndexAny(rest, " \t")
		if idx < 0 {
			return ProfileEntry{}, false
		}
		cols[i] = rest[:idx]
		rest = rest[idx:]
	}
	fnRaw := strings.TrimSpace(rest)
	if fnRaw == "" {
		return ProfileEntry{}, false
	}
	fnName, fileRef, lineNum := splitPprofFuncLocation(fnRaw)
	return ProfileEntry{
		Flat:     cols[0],
		FlatPct:  cols[1],
		SumPct:   cols[2],
		Cum:      cols[3],
		CumPct:   cols[4],
		Function: fnName,
		File:     fileRef,
		Line:     lineNum,
	}, true
}

func splitPprofFuncLocation(raw string) (fn, file string, line int) {
	// With `-lines`, pprof formats the trailing column as:
	//   `pkg.Func /abs/or/rel/file.go:123`
	//   `pkg.Func /Users/me/My Project/file.go:123 (inline)`
	//   `pkg.Func C:\Users\My User\proj\file.go:123`
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", 0
	}

	core := trimmed
	if strings.HasSuffix(core, " (inline)") {
		core = strings.TrimRight(strings.TrimSuffix(core, " (inline)"), " \t")
	}

	colon := strings.LastIndexByte(core, ':')
	if colon <= 0 || colon >= len(core)-1 {
		return raw, "", 0
	}
	n, err := strconv.Atoi(core[colon+1:])
	if err != nil || n <= 0 {
		return raw, "", 0
	}

	prefix := core[:colon]
	splitIdx := findPprofLocationSplit(prefix)
	if splitIdx <= 0 {
		return raw, "", 0
	}
	fnPart := strings.TrimRight(prefix[:splitIdx], " \t")
	filePart := strings.TrimLeft(prefix[splitIdx:], " \t")
	if fnPart == "" || filePart == "" {
		return raw, "", 0
	}
	return fnPart, filePart, n
}

func findPprofLocationSplit(prefix string) int {
	// Pass 1: prefer the first whitespace boundary followed directly by an
	// absolute Unix path (`/...`), Windows drive path (`C:\...` or `C:/...`),
	// or Windows UNC path (`\\...`), so paths with spaces and C++/generic
	// function names containing spaces both split accurately.
	for i := 0; i < len(prefix); {
		if prefix[i] != ' ' && prefix[i] != '\t' {
			i++
			continue
		}
		wsStart := i
		for i < len(prefix) && (prefix[i] == ' ' || prefix[i] == '\t') {
			i++
		}
		if wsStart > 0 && i < len(prefix) && startsLikeAbsolutePath(prefix[i:]) {
			return wsStart
		}
	}

	// Pass 2: relative file paths (which may also contain spaces, e.g.
	// `example.com/app.Run pkg/my dir/work.go`) begin after the first
	// whitespace outside balanced (), [], <> signature brackets.
	depth := 0
	firstWS := -1
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case '(', '[', '<':
			depth++
		case ')', ']', '>':
			if depth > 0 {
				depth--
			}
		case ' ', '\t':
			if i > 0 {
				if firstWS < 0 {
					firstWS = i
				}
				if depth == 0 {
					return i
				}
			}
		}
	}
	return firstWS
}

func startsLikeAbsolutePath(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '/' || strings.HasPrefix(s, `\\`) {
		return true
	}
	if len(s) >= 3 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) &&
		s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return true
	}
	return false
}
