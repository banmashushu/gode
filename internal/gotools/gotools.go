package gotools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// TestRequest configures a structured `go test -json` run.
type TestRequest struct {
	Root        string       `json:"root,omitempty"`         // optional workspace root alias or path (multi-root)
	Package     string       `json:"package,omitempty"`      // default "./..."
	Packages    []string     `json:"packages,omitempty"`     // optional multiple package patterns (overrides Package when non-empty)
	ExtraFlags  []string     `json:"extra_flags,omitempty"`  // validated safe go test flags (e.g. -mod=readonly, -v, -short)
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
	Passed             int                     `json:"passed"`
	Failed             int                     `json:"failed"`
	Skipped            int                     `json:"skipped"`
	BuildErr           string                  `json:"build_error,omitempty"`
	FailedPackages     []string                `json:"failed_packages,omitempty"`
	ExitCode           int                     `json:"exit_code,omitempty"`
	ExitErr            string                  `json:"exit_err,omitempty"`
	Truncated          bool                    `json:"truncated,omitempty"`
	NoTests            bool                    `json:"no_tests,omitempty"`
	SnapshotIncomplete bool                    `json:"snapshot_incomplete,omitempty"`
	SnapshotWarnings   []string                `json:"snapshot_warnings,omitempty"`
	EffectiveCommand   string                  `json:"effective_command,omitempty"`
	VerifyMode         string                  `json:"verify_mode,omitempty"`
	DirtyBuffers       []string                `json:"dirty_buffers,omitempty"`
	BufferVersions     map[string]uint64       `json:"buffer_versions,omitempty"`
	Cases              []TestCaseResult        `json:"cases"`
	Coverage           map[string]map[int]bool `json:"coverage,omitempty"`     // file suffix/path -> 1-based line -> covered
	CoveragePct        float64                 `json:"coverage_pct,omitempty"` // overall statement coverage %
}

// HasFailure reports whether the test run encountered any failure, build error,
// non-zero exit status, package-level failure, or truncated output.
func (r *TestReport) HasFailure() bool {
	return r == nil ||
		r.Failed > 0 ||
		r.BuildErr != "" ||
		r.ExitErr != "" ||
		len(r.FailedPackages) > 0 ||
		r.Truncated ||
		r.ExitCode != 0
}

// PassedVerificationGate reports whether the test run is a complete, trustworthy
// verification pass: no failures/errors/truncation, complete snapshot (when temp
// snapshot is used), NoTests is false, and at least one test actually passed.
func (r *TestReport) PassedVerificationGate() bool {
	return r != nil &&
		!r.HasFailure() &&
		!r.SnapshotIncomplete &&
		!r.NoTests &&
		r.Passed > 0
}

const forbiddenTestPkgChars = ";|&$`<>(){}\"'\n\r\x00"

const forbiddenGoTestCmdChars = ";|&$`><()\n\r\x00"

// ValidateTestPackageArg validates a single `go test` package argument,
// rejecting empty values, leading '-' flag injections, and shell metacharacters.
func ValidateTestPackageArg(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.HasPrefix(p, "-") || strings.ContainsAny(p, forbiddenTestPkgChars) {
		return "", fmt.Errorf("invalid go package pattern %q", raw)
	}
	return p, nil
}

// NormalizeTestPackageArgs validates a slice of `go test` package arguments.
// When pkgs is empty, it defaults to []string{"./..."}.
func NormalizeTestPackageArgs(pkgs []string) ([]string, error) {
	if len(pkgs) == 0 {
		return []string{"./..."}, nil
	}
	out := make([]string, 0, len(pkgs))
	for _, raw := range pkgs {
		p, err := ValidateTestPackageArg(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func tokenizeGoTestCommand(raw string) ([]string, error) {
	if strings.ContainsAny(raw, forbiddenGoTestCmdChars) {
		return nil, fmt.Errorf("unsupported shell syntax in go test command %q", raw)
	}
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '"' && ch == '\\' && i+1 < len(raw) && (raw[i+1] == '"' || raw[i+1] == '\\') {
				i++
				cur.WriteByte(raw[i])
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case ' ', '\t':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '\'', '"':
			quote = ch
			inToken = true
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unbalanced quote in go test command %q", raw)
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

func isBareGoTestPackageToken(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "/") {
		return false
	}
	return tok == "." || tok == "..." || strings.HasPrefix(tok, "./") || strings.Contains(tok, "/")
}

func parseGoTestBoolValue(rawFlag, val string, hasEq bool) (bool, error) {
	if !hasEq {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "t", "true":
		return true, nil
	case "0", "f", "false":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q for go test flag %q", val, rawFlag)
	}
}

func validateGoTestMod(val string) (string, error) {
	switch val {
	case "readonly", "vendor", "mod":
		return val, nil
	default:
		return "", fmt.Errorf("invalid -mod value %q: expected readonly, vendor, or mod", val)
	}
}

func validateGoTestCount(val string) (string, error) {
	if val == "" || strings.TrimSpace(val) != val || strings.HasPrefix(val, "+") || strings.HasPrefix(val, "-") {
		return "", fmt.Errorf("invalid -count value %q: expected non-negative integer", val)
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 {
		return "", fmt.Errorf("invalid -count value %q: expected non-negative integer", val)
	}
	return strconv.Itoa(n), nil
}

func validateGoTestParallel(val string) (string, error) {
	if val == "" || strings.TrimSpace(val) != val || strings.HasPrefix(val, "+") || strings.HasPrefix(val, "-") {
		return "", fmt.Errorf("invalid -parallel value %q: expected positive integer", val)
	}
	n, err := strconv.Atoi(val)
	if err != nil || n <= 0 {
		return "", fmt.Errorf("invalid -parallel value %q: expected positive integer", val)
	}
	return strconv.Itoa(n), nil
}

func validateGoTestTimeout(val string) (string, error) {
	if val == "" || strings.TrimSpace(val) != val {
		return "", fmt.Errorf("invalid -timeout value %q: expected valid Go duration", val)
	}
	d, err := time.ParseDuration(val)
	if err != nil || d < 0 {
		return "", fmt.Errorf("invalid -timeout value %q: expected non-negative Go duration", val)
	}
	return val, nil
}

func validateGoTestTags(val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return fmt.Errorf("invalid -tags value %q: tag list must not be empty", val)
	}
	if strings.ContainsAny(val, forbiddenGoTestCmdChars) {
		return fmt.Errorf("invalid -tags value %q: forbidden characters", val)
	}
	var rawTags []string
	if strings.Contains(trimmed, ",") {
		for _, part := range strings.Split(trimmed, ",") {
			if strings.TrimSpace(part) == "" {
				return fmt.Errorf("invalid -tags value %q: empty tag", val)
			}
			rawTags = append(rawTags, strings.Fields(part)...)
		}
	} else {
		rawTags = strings.Fields(trimmed)
	}
	if len(rawTags) == 0 {
		return fmt.Errorf("invalid -tags value %q: tag list must not be empty", val)
	}
	for _, tag := range rawTags {
		if tag == "" {
			return fmt.Errorf("invalid -tags value %q: empty tag", val)
		}
		for i, r := range tag {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' {
				continue
			}
			if r == '-' && i > 0 {
				continue
			}
			return fmt.Errorf("invalid build tag %q in -tags=%q", tag, val)
		}
	}
	return nil
}

func validateGoTestRegexFlag(name, val string) (string, error) {
	if strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("invalid -%s value %q: regex must not be empty", name, val)
	}
	if strings.ContainsAny(val, forbiddenGoTestCmdChars) {
		return "", fmt.Errorf("invalid -%s value %q: forbidden characters", name, val)
	}
	if _, err := regexp.Compile(val); err != nil {
		return "", fmt.Errorf("invalid -%s regex %q: %w", name, val, err)
	}
	return val, nil
}

func parseGoTestFlagTokens(tokens []string, allowPositional bool) (flags []string, pkgs []string, race bool, err error) {
	flagIndex := make(map[string]int)
	setFlag := func(name, formatted string) {
		if idx, exists := flagIndex[name]; exists {
			flags[idx] = formatted
			return
		}
		flagIndex[name] = len(flags)
		flags = append(flags, formatted)
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if strings.ContainsAny(tok, forbiddenGoTestCmdChars) {
			return nil, nil, false, fmt.Errorf("unsupported shell syntax in go test token %q", tok)
		}
		if !strings.HasPrefix(tok, "-") {
			if !allowPositional {
				return nil, nil, false, fmt.Errorf("unexpected positional argument %q in go test flags", tok)
			}
			validPkg, vErr := ValidateTestPackageArg(tok)
			if vErr != nil {
				return nil, nil, false, vErr
			}
			pkgs = append(pkgs, validPkg)
			continue
		}
		if tok == "-" || tok == "--" {
			return nil, nil, false, fmt.Errorf("unsupported go test flag %q", tok)
		}
		stripped := strings.TrimPrefix(tok, "-")
		stripped = strings.TrimPrefix(stripped, "-")
		if stripped == "" || strings.HasPrefix(stripped, "-") {
			return nil, nil, false, fmt.Errorf("unsupported go test flag %q", tok)
		}
		name, eqVal, hasEq := strings.Cut(stripped, "=")

		switch name {
		case "json":
			v, bErr := parseGoTestBoolValue(tok, eqVal, hasEq)
			if bErr != nil {
				return nil, nil, false, bErr
			}
			if !v {
				return nil, nil, false, fmt.Errorf("unsupported go test flag %q: -json cannot be disabled", tok)
			}
			// Deduplicated because RunTests always passes -json.
		case "race":
			v, bErr := parseGoTestBoolValue(tok, eqVal, hasEq)
			if bErr != nil {
				return nil, nil, false, bErr
			}
			race = v
		case "v", "short", "failfast":
			v, bErr := parseGoTestBoolValue(tok, eqVal, hasEq)
			if bErr != nil {
				return nil, nil, false, bErr
			}
			if v {
				setFlag(name, "-"+name)
			} else {
				setFlag(name, "-"+name+"=false")
			}
		case "mod", "count", "tags", "run", "skip", "timeout", "parallel":
			val := eqVal
			if !hasEq {
				if i+1 >= len(tokens) {
					return nil, nil, false, fmt.Errorf("missing value for go test flag %q", tok)
				}
				i++
				val = tokens[i]
				if strings.ContainsAny(val, forbiddenGoTestCmdChars) {
					return nil, nil, false, fmt.Errorf("unsupported shell syntax in value %q for go test flag %q", val, tok)
				}
			}
			var validated string
			var vErr error
			switch name {
			case "mod":
				validated, vErr = validateGoTestMod(val)
			case "count":
				validated, vErr = validateGoTestCount(val)
			case "tags":
				vErr = validateGoTestTags(val)
				validated = val
			case "run", "skip":
				validated, vErr = validateGoTestRegexFlag(name, val)
			case "timeout":
				validated, vErr = validateGoTestTimeout(val)
			case "parallel":
				validated, vErr = validateGoTestParallel(val)
			}
			if vErr != nil {
				return nil, nil, false, vErr
			}
			setFlag(name, "-"+name+"="+validated)
		default:
			return nil, nil, false, fmt.Errorf("unsupported go test flag %q", tok)
		}
	}
	return flags, pkgs, race, nil
}

// ValidateTestExtraFlags validates and canonicalizes explicit allowlisted `go test`
// flags (such as -mod=readonly, -v, -short, -tags=..., -run=..., -count=...) for TestRequest.
func ValidateTestExtraFlags(rawFlags []string) (flags []string, race bool, err error) {
	if len(rawFlags) == 0 {
		return nil, false, nil
	}
	flags, _, race, err = parseGoTestFlagTokens(rawFlags, false)
	if err != nil {
		return nil, false, err
	}
	return flags, race, nil
}

// ParseGoTestCommand parses and validates a configured `go test` command string
// (or bare Go package patterns like `./internal/foo`). It preserves allowlisted
// safe flags with exact semantics and explicitly rejects any unknown flag or
// shell metacharacter instead of silently dropping arguments.
func ParseGoTestCommand(raw string) (flags []string, pkgs []string, race bool, err error) {
	tokens, err := tokenizeGoTestCommand(raw)
	if err != nil {
		return nil, nil, false, err
	}
	if len(tokens) == 0 {
		return nil, []string{"./..."}, false, nil
	}
	if tokens[0] == "go" {
		if len(tokens) < 2 || tokens[1] != "test" {
			return nil, nil, false, fmt.Errorf("unsupported go test command %q: expected 'go test ...'", raw)
		}
		flags, rawPkgs, race, err := parseGoTestFlagTokens(tokens[2:], true)
		if err != nil {
			return nil, nil, false, err
		}
		pkgs, err = NormalizeTestPackageArgs(rawPkgs)
		if err != nil {
			return nil, nil, false, err
		}
		return flags, pkgs, race, nil
	}
	// Bare package args mode (e.g. "./internal/foo" or ". ./pkg").
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "-") {
			return nil, nil, false, fmt.Errorf("unsupported go test flag %q", tok)
		}
		if !isBareGoTestPackageToken(tok) {
			return nil, nil, false, fmt.Errorf("unsupported go test command %q: expected 'go test ...'", raw)
		}
	}
	pkgs, err = NormalizeTestPackageArgs(tokens)
	if err != nil {
		return nil, nil, false, err
	}
	return nil, pkgs, false, nil
}

func hasParsedTestFlag(flags []string, name string) bool {
	exact := "-" + name
	prefix := exact + "="
	for _, f := range flags {
		if f == exact || strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func resolveTestRequestPackages(req TestRequest) ([]string, error) {
	if len(req.Packages) > 0 {
		return NormalizeTestPackageArgs(req.Packages)
	}
	pkg := strings.TrimSpace(req.Package)
	if pkg == "" {
		return []string{"./..."}, nil
	}
	valid, err := ValidateTestPackageArg(pkg)
	if err != nil {
		return nil, err
	}
	return []string{valid}, nil
}

func formatEffectiveCommand(bin string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, bin)
	for _, a := range args {
		if strings.ContainsAny(a, " \t") {
			parts = append(parts, strconv.Quote(a))
		} else {
			parts = append(parts, a)
		}
	}
	return strings.Join(parts, " ")
}

type goTestEvent struct {
	Action      string  `json:"Action"`
	Package     string  `json:"Package"`
	Test        string  `json:"Test"`
	Elapsed     float64 `json:"Elapsed"`
	Output      string  `json:"Output"`
	ImportPath  string  `json:"ImportPath"`
	FailedBuild string  `json:"FailedBuild"`
}

func normalizeTestPackageName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if sp := strings.IndexByte(s, ' '); sp > 0 {
		s = s[:sp]
	}
	return s
}

// ErrDirIdentityDrifted indicates that the target test directory's physical
// identity (inode/device or canonical path) changed before or during test
// execution, aborting or invalidating the test run.
var ErrDirIdentityDrifted = errors.New("test directory physical identity changed")

// ErrProcessGroupCleanupFailed indicates that after a child command exited or
// was cancelled/killed, one or more descendant processes in its process group
// could not be confirmed exited within the cleanup deadline.
var ErrProcessGroupCleanupFailed = errors.New("process group cleanup did not finish")

const maxWatchSymlinkHops = 40

type symlinkChainNode struct {
	Path      string
	Parent    string
	Base      string
	IsSymlink bool
	IsDir     bool
	Required  bool
}

func makeAbsRawWatchPath(p string) string {
	if p == "" {
		return ""
	}
	if strings.TrimSpace(p) == "" {
		if _, err := os.Lstat(p); err != nil {
			return ""
		}
	}
	if filepath.IsAbs(p) {
		return p
	}
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return p
	}
	if strings.HasSuffix(wd, string(os.PathSeparator)) {
		return wd + p
	}
	return wd + string(os.PathSeparator) + p
}

func splitWatchPathRootAndComps(p string) (volRoot string, comps []string) {
	volLen := len(filepath.VolumeName(p))
	idx := volLen
	if idx < len(p) && (os.IsPathSeparator(p[idx]) || p[idx] == '/') {
		for idx < len(p) && (os.IsPathSeparator(p[idx]) || p[idx] == '/') {
			idx++
		}
		if volLen > 0 {
			volRoot = p[:volLen] + string(os.PathSeparator)
		} else {
			volRoot = string(os.PathSeparator)
		}
	} else if volLen > 0 {
		volRoot = p[:volLen]
	}
	rest := p[idx:]
	for start := 0; start < len(rest); {
		for start < len(rest) && (os.IsPathSeparator(rest[start]) || rest[start] == '/') {
			start++
		}
		end := start
		for end < len(rest) && !os.IsPathSeparator(rest[end]) && rest[end] != '/' {
			end++
		}
		if end > start {
			comps = append(comps, rest[start:end])
		}
		start = end
	}
	return volRoot, comps
}

func splitWatchPathParentBase(p string) (parent, base string) {
	volLen := len(filepath.VolumeName(p))
	rootEnd := volLen
	for rootEnd < len(p) && (os.IsPathSeparator(p[rootEnd]) || p[rootEnd] == '/') {
		rootEnd++
	}
	end := len(p)
	for end > rootEnd && (os.IsPathSeparator(p[end-1]) || p[end-1] == '/') {
		end--
	}
	if end <= rootEnd {
		return "", ""
	}
	sep := end - 1
	for sep >= rootEnd && !os.IsPathSeparator(p[sep]) && p[sep] != '/' {
		sep--
	}
	base = p[sep+1 : end]
	if sep < rootEnd {
		parent = p[:rootEnd]
	} else {
		pEnd := sep
		for pEnd > rootEnd && (os.IsPathSeparator(p[pEnd-1]) || p[pEnd-1] == '/') {
			pEnd--
		}
		parent = p[:pEnd]
	}
	return parent, base
}

func joinWatchPathRaw(parent, comp string) string {
	if parent == "" {
		return comp
	}
	last := parent[len(parent)-1]
	if os.IsPathSeparator(last) || last == '/' {
		return parent + comp
	}
	return parent + string(os.PathSeparator) + comp
}

// collectSymlinkChainWatchPaths walks rawPath component-by-component and
// hop-by-hop across every symbolic link (up to maxWatchSymlinkHops), recording
// every traversed ancestor directory, intermediate directory, intermediate
// symlink node, and final resolved target without lexically collapsing
// "<symlink>/.." or stripping significant whitespace.
func collectSymlinkChainWatchPaths(rawPath string) ([]symlinkChainNode, string, error) {
	absRaw := makeAbsRawWatchPath(rawPath)
	if absRaw == "" {
		return nil, "", fmt.Errorf("empty watch path")
	}
	volRoot, pending := splitWatchPathRootAndComps(absRaw)
	if volRoot == "" {
		return nil, "", fmt.Errorf("watch path %q is not absolute", rawPath)
	}

	var nodes []symlinkChainNode
	byPath := make(map[string]int)
	addNode := func(p string, isSym, isDir, req bool) {
		if p == "" || p == volRoot {
			return
		}
		if idx, ok := byPath[p]; ok {
			if req {
				nodes[idx].Required = true
			}
			nodes[idx].IsSymlink = isSym
			nodes[idx].IsDir = isDir
			return
		}
		parent, base := splitWatchPathParentBase(p)
		byPath[p] = len(nodes)
		nodes = append(nodes, symlinkChainNode{
			Path:      p,
			Parent:    parent,
			Base:      base,
			IsSymlink: isSym,
			IsDir:     isDir,
			Required:  req,
		})
	}
	markRequired := func(p string) {
		if p == "" || p == volRoot {
			return
		}
		if idx, ok := byPath[p]; ok {
			nodes[idx].Required = true
		}
	}

	cur := volRoot
	linksFollowed := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if parent, _ := splitWatchPathParentBase(cur); parent != "" {
				cur = parent
			}
			continue
		}
		next := joinWatchPathRaw(cur, comp)
		fi, err := os.Lstat(next)
		if err != nil {
			return nil, "", fmt.Errorf("lstat watch node %q: %w", next, err)
		}
		isSym := fi.Mode()&os.ModeSymlink != 0
		isDir := !isSym && fi.IsDir()
		isLeaf := len(pending) == 0 && !isSym
		// Direct entries under the OS filesystem root (e.g. macOS `/var -> private/var`,
		// `/tmp -> private/tmp`) may return EPERM/EACCES under sandboxing when opened
		// with O_EVTONLY|O_SYMLINK; treat them as best-effort while keeping every
		// deeper symlink hop (such as multi-hop project aliases) and leaf strictly
		// required.
		isTopLevelRootEntry := cur == volRoot
		req := (isSym && !isTopLevelRootEntry) || isLeaf
		addNode(next, isSym, isDir, req)
		if req {
			markRequired(cur)
		}
		if isSym {
			linksFollowed++
			if linksFollowed > maxWatchSymlinkHops {
				return nil, "", fmt.Errorf("too many symbolic link hops resolving %q", rawPath)
			}
			target, readErr := os.Readlink(next)
			if readErr != nil {
				return nil, "", fmt.Errorf("readlink %q: %w", next, readErr)
			}
			tVol, tComps := splitWatchPathRootAndComps(target)
			if tVol != "" {
				cur = tVol
			}
			nextPending := make([]string, 0, len(tComps)+len(pending))
			nextPending = append(nextPending, tComps...)
			nextPending = append(nextPending, pending...)
			pending = nextPending
			continue
		}
		if !isDir && len(pending) > 0 {
			return nil, "", fmt.Errorf("watch path component %q is not a directory", next)
		}
		cur = next
	}

	if cur != "" && cur != volRoot {
		if fi, err := os.Lstat(cur); err == nil {
			isSym := fi.Mode()&os.ModeSymlink != 0
			addNode(cur, isSym, !isSym && fi.IsDir(), true)
			if parent, _ := splitWatchPathParentBase(cur); parent != "" {
				markRequired(parent)
			}
		} else {
			return nil, "", fmt.Errorf("lstat resolved watch target %q: %w", cur, err)
		}
	}
	return nodes, cur, nil
}

type testDirIdentityGuardKey struct{}

// DirWatchRole classifies a kernel watch target's drift handling policy.
type DirWatchRole uint8

const (
	// WatchRoleCritical latches fatal ErrDirIdentityDrifted immediately on any
	// kernel mutation (directory inode, symlink hop, .git metadata,
	// files-backend HEAD, or a linked worktree's private reftable tables.list).
	WatchRoleCritical DirWatchRole = iota

	// WatchRoleSharedReftable monitors a shared reftable tables.list (and its
	// parent reftable directory for re-arming). Mutations mark verification
	// pending, re-arm the new inode outside the watcher lock, and invoke
	// VerifyShared; only unprovable or protected-ref updates latch fatal drift.
	WatchRoleSharedReftable
)

// DirWatchTarget describes a physical directory, critical Git metadata path,
// or shared reftable tables.list monitored by OS kernel events (kqueue on
// macOS, inotify on Linux) during test, vet, benchmark, or profile execution.
type DirWatchTarget struct {
	RawDir       string
	CanonDir     string
	GitHeadPath  string
	Role         DirWatchRole
	VerifyShared func() error // required when Role == WatchRoleSharedReftable; fail-closed if nil
}

type testDirWatchTargetsKey struct{}

func composeWatchVerifiers(a, b func() error) func() error {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return func() error {
		if err := a(); err != nil {
			return err
		}
		return b()
	}
}

// WithTestDirWatchTargets attaches one or more role-tagged kernel event watch
// targets to ctx. Multiple calls compose in registration order.
func WithTestDirWatchTargets(ctx context.Context, targets ...DirWatchTarget) context.Context {
	if len(targets) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prev := testDirWatchTargetsFromContext(ctx)
	next := make([]DirWatchTarget, 0, len(prev)+len(targets))
	next = append(next, prev...)
	changed := false
	for _, target := range targets {
		if target.RawDir == "" && target.CanonDir == "" && target.GitHeadPath == "" {
			continue
		}
		dup := false
		for i := range next {
			ex := &next[i]
			if ex.RawDir == target.RawDir && ex.CanonDir == target.CanonDir && ex.GitHeadPath == target.GitHeadPath && ex.Role == target.Role {
				if target.Role == WatchRoleSharedReftable {
					if target.VerifyShared != nil {
						ex.VerifyShared = composeWatchVerifiers(ex.VerifyShared, target.VerifyShared)
						changed = true
					}
				}
				dup = true
				break
			}
		}
		if !dup {
			next = append(next, target)
			changed = true
		}
	}
	if !changed {
		return ctx
	}
	return context.WithValue(ctx, testDirWatchTargetsKey{}, next)
}

// WithTestDirWatchTarget attaches a critical kernel event watch target (raw
// entry dir, canonical physical dir, and optional <gitDir>/HEAD path) to ctx so
// RunTests observes sub-millisecond swap-then-restore or branch
// checkout-then-restore events without polling blind spots. Multiple calls
// compose in order.
func WithTestDirWatchTarget(ctx context.Context, rawDir, canonDir, gitHeadPath string) context.Context {
	if rawDir == "" && canonDir == "" && gitHeadPath == "" {
		return ctx
	}
	return WithTestDirWatchTargets(ctx, DirWatchTarget{
		RawDir:      rawDir,
		CanonDir:    canonDir,
		GitHeadPath: gitHeadPath,
		Role:        WatchRoleCritical,
	})
}

// WithTestDirSharedReftableWatch attaches a shared reftable tables.list watch
// target with its proof verifier to ctx.
func WithTestDirSharedReftableWatch(ctx context.Context, tablesListPath string, verify func() error) context.Context {
	if tablesListPath == "" {
		return ctx
	}
	return WithTestDirWatchTargets(ctx, DirWatchTarget{
		GitHeadPath:  tablesListPath,
		Role:         WatchRoleSharedReftable,
		VerifyShared: verify,
	})
}

func testDirWatchTargetsFromContext(ctx context.Context) []DirWatchTarget {
	if ctx == nil {
		return nil
	}
	targets, _ := ctx.Value(testDirWatchTargetsKey{}).([]DirWatchTarget)
	if len(targets) == 0 {
		return nil
	}
	out := make([]DirWatchTarget, len(targets))
	copy(out, targets)
	return out
}

func defaultWatchTargetForDir(rootDir string) DirWatchTarget {
	if rootDir == "" {
		return DirWatchTarget{}
	}
	raw := makeAbsRawWatchPath(rootDir)
	canon := raw
	if eval, err := filepath.EvalSymlinks(raw); err == nil && eval != "" {
		canon = filepath.Clean(eval)
	}
	return DirWatchTarget{
		RawDir:   raw,
		CanonDir: canon,
	}
}

// WithTestDirIdentityGuard attaches a physical-directory identity verifier to
// ctx. RunTests invokes verify before cmd.Start(), continuously while the child
// `go test` process executes, and once more after cmd.Wait(). If verify fails
// at any point (including a mid-test swap-then-restore), RunTests refuses to
// start or terminates the child process and returns an incomplete failed
// TestReport alongside an error wrapping ErrDirIdentityDrifted. Multiple guards
// attached to ctx are composed in registration order.
func WithTestDirIdentityGuard(ctx context.Context, verify func() error) context.Context {
	if verify == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prev := testDirIdentityGuardFromContext(ctx)
	if prev == nil {
		return context.WithValue(ctx, testDirIdentityGuardKey{}, verify)
	}
	return context.WithValue(ctx, testDirIdentityGuardKey{}, func() error {
		if err := prev(); err != nil {
			return err
		}
		return verify()
	})
}

func testDirIdentityGuardFromContext(ctx context.Context) func() error {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(testDirIdentityGuardKey{}).(func() error)
	return fn
}

func wrapDirIdentityDriftErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrDirIdentityDrifted) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrDirIdentityDrifted, err)
}

func buildDirIdentityDriftedReport(effectiveCmd string, driftErr error) *TestReport {
	msg := driftErr.Error()
	return &TestReport{
		EffectiveCommand:   effectiveCmd,
		VerifyMode:         "disk",
		SnapshotIncomplete: true,
		SnapshotWarnings:   []string{msg},
		BuildErr:           msg,
		ExitErr:            msg,
	}
}

// RunTests executes `go test -json` and returns structured pass/fail results.
func RunTests(ctx context.Context, rootDir string, req TestRequest) (*TestReport, error) {
	pkgArgs, err := resolveTestRequestPackages(req)
	if err != nil {
		return nil, err
	}
	extraFlags, extraRace, err := ValidateTestExtraFlags(req.ExtraFlags)
	if err != nil {
		return nil, err
	}
	hasCount := hasParsedTestFlag(extraFlags, "count")
	hasMod := hasParsedTestFlag(extraFlags, "mod")
	hasRun := hasParsedTestFlag(extraFlags, "run")

	args := []string{"test", "-json"}
	if req.Race || extraRace {
		args = append(args, "-race")
	}
	args = append(args, extraFlags...)
	if req.ModReadonly && !hasMod {
		args = append(args, "-mod=readonly")
	}
	if !hasCount {
		args = append(args, "-count=1")
	}
	if strings.TrimSpace(req.Run) != "" && !hasRun {
		args = append(args, "-run", req.Run)
	}

	dirGuard := testDirIdentityGuardFromContext(ctx)
	watchTargets := testDirWatchTargetsFromContext(ctx)
	if dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			wrapped := wrapDirIdentityDriftErr(driftErr)
			return buildDirIdentityDriftedReport(formatEffectiveCommand("go", append(append([]string(nil), args...), pkgArgs...)), wrapped), wrapped
		}
	}

	var coverFile string
	if req.Coverage {
		if tmpDir, err := os.MkdirTemp("", "gode-cov-*"); err == nil {
			defer os.RemoveAll(tmpDir)
			coverFile = filepath.Join(tmpDir, "cover.out")
			args = append(args, "-coverprofile="+coverFile)
		}
	}
	args = append(args, pkgArgs...)
	effectiveCmd := formatEffectiveCommand("go", args)

	needEventWatch := dirGuard != nil || len(watchTargets) > 0
	if needEventWatch && len(watchTargets) == 0 {
		if defTarget := defaultWatchTargetForDir(rootDir); defTarget.RawDir != "" || defTarget.CanonDir != "" {
			watchTargets = []DirWatchTarget{defTarget}
		}
	}

	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := exec.CommandContext(cmdCtx, "go", args...)
	cmd.Dir = rootDir
	cmd.Env = os.Environ()
	ConfigureProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	// Arm OS kernel directory/HEAD event watch BEFORE the final pre-launch gate
	// and cmd.Start() so even a sub-millisecond swap-then-restore is latched.
	var dirWatch *DirEventWatch
	if needEventWatch {
		var watchErr error
		dirWatch, watchErr = StartDirEventWatchMulti(watchTargets)
		if watchErr != nil {
			wrapped := wrapDirIdentityDriftErr(fmt.Errorf("arm directory event watch: %w", watchErr))
			return buildDirIdentityDriftedReport(effectiveCmd, wrapped), wrapped
		}
		defer dirWatch.Close()
	}

	// Final physical directory identity gate immediately AFTER watch arming and
	// right BEFORE cmd.Start() so a directory/branch swap right before launch
	// never executes replacement tests.
	if dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			wrapped := wrapDirIdentityDriftErr(driftErr)
			return buildDirIdentityDriftedReport(effectiveCmd, wrapped), wrapped
		}
	}
	if dirWatch != nil {
		if driftErr := dirWatch.WaitPending(); driftErr != nil {
			wrapped := wrapDirIdentityDriftErr(driftErr)
			return buildDirIdentityDriftedReport(effectiveCmd, wrapped), wrapped
		}
		if driftErr := dirWatch.Drifted(); driftErr != nil {
			wrapped := wrapDirIdentityDriftErr(driftErr)
			return buildDirIdentityDriftedReport(effectiveCmd, wrapped), wrapped
		}
	}

	if err := cmd.Start(); err != nil {
		if dirWatch != nil {
			if driftErr := dirWatch.DrainCheck(); driftErr != nil {
				wrapped := wrapDirIdentityDriftErr(driftErr)
				return buildDirIdentityDriftedReport(effectiveCmd, wrapped), wrapped
			}
		}
		if dirGuard != nil {
			if driftErr := dirGuard(); driftErr != nil {
				wrapped := wrapDirIdentityDriftErr(driftErr)
				return buildDirIdentityDriftedReport(effectiveCmd, wrapped), wrapped
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &TestReport{
				EffectiveCommand: effectiveCmd,
				VerifyMode:       "disk",
				ExitErr:          ctxErr.Error(),
				BuildErr:         ctxErr.Error(),
			}, ctxErr
		}
		return nil, err
	}

	pg := AttachProcessGroup(cmd)
	defer pg.Close()

	var (
		driftMu       sync.Mutex
		detectedDrift error
		watchStop     chan struct{}
		watchStopOnce sync.Once
		watchWG       sync.WaitGroup
	)
	recordDrift := func(err error) {
		if err == nil {
			return
		}
		driftMu.Lock()
		if detectedDrift == nil {
			detectedDrift = wrapDirIdentityDriftErr(err)
		}
		driftMu.Unlock()
		_ = pg.Kill()
		cmdCancel()
	}
	getDrift := func() error {
		driftMu.Lock()
		defer driftMu.Unlock()
		return detectedDrift
	}
	if dirWatch != nil {
		if driftErr := dirWatch.Drifted(); driftErr != nil {
			recordDrift(driftErr)
		}
	}
	if dirGuard != nil && getDrift() == nil {
		if driftErr := dirGuard(); driftErr != nil {
			recordDrift(driftErr)
		}
	}
	if getDrift() == nil {
		stopCh := make(chan struct{})
		watchStop = stopCh
		if dirWatch != nil {
			watchWG.Add(1)
			go func(ch <-chan struct{}) {
				defer watchWG.Done()
				evCh := dirWatch.Events()
				for {
					select {
					case <-ch:
						return
					case <-cmdCtx.Done():
						_ = pg.Kill()
						return
					case evErr := <-evCh:
						if evErr != nil {
							recordDrift(evErr)
							return
						}
					}
				}
			}(stopCh)
		}
		if dirGuard != nil {
			watchWG.Add(1)
			go func(ch <-chan struct{}) {
				defer watchWG.Done()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-ch:
						return
					case <-cmdCtx.Done():
						_ = pg.Kill()
						return
					case <-ticker.C:
						if driftErr := dirGuard(); driftErr != nil {
							recordDrift(driftErr)
							return
						}
					}
				}
			}(stopCh)
		} else if dirWatch == nil {
			watchWG.Add(1)
			go func(ch <-chan struct{}) {
				defer watchWG.Done()
				select {
				case <-ch:
				case <-cmdCtx.Done():
					_ = pg.Kill()
				}
			}(stopCh)
		}
	}
	stopWatcher := func() {
		watchStopOnce.Do(func() {
			if watchStop != nil {
				close(watchStop)
				watchWG.Wait()
			}
		})
	}
	defer stopWatcher()

	report := &TestReport{
		EffectiveCommand: effectiveCmd,
		VerifyMode:       "disk",
	}
	type key struct{ pkg, test string }
	outputs := make(map[key]*strings.Builder)
	order := make([]key, 0)
	seen := make(map[key]bool)
	results := make(map[key]*TestCaseResult)

	pkgOutputs := make(map[string]*strings.Builder)
	pkgOrder := make([]string, 0)
	pkgSeen := make(map[string]bool)
	pkgFailed := make(map[string]bool)
	pkgHasFailedTest := make(map[string]bool)

	buildOutputs := make(map[string]*strings.Builder)
	buildOrder := make([]string, 0)
	buildSeen := make(map[string]bool)
	failedBuildPaths := make(map[string]bool)
	failedBuildOrder := make([]string, 0)
	hasBuildFail := false

	failedPkgSeen := make(map[string]bool)
	addFailedPkg := func(raw string) {
		pkgName := normalizeTestPackageName(raw)
		if pkgName == "" || failedPkgSeen[pkgName] {
			return
		}
		failedPkgSeen[pkgName] = true
		report.FailedPackages = append(report.FailedPackages, pkgName)
	}
	recordFailedBuild := func(imp string) {
		imp = strings.TrimSpace(imp)
		hasBuildFail = true
		if imp == "" {
			return
		}
		if !failedBuildPaths[imp] {
			failedBuildPaths[imp] = true
			failedBuildOrder = append(failedBuildOrder, imp)
		}
		addFailedPkg(imp)
	}

	var nonJSONErrs strings.Builder
	var unattributedPkgErrs strings.Builder

	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			if line != "" {
				nonJSONErrs.WriteString(line + "\n")
				if req.OnLine != nil {
					req.OnLine(line)
				}
			}
			continue
		}
		var ev goTestEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			if line != "" {
				nonJSONErrs.WriteString(line + "\n")
			}
			continue
		}
		if req.OnLine != nil && (ev.Action == "output" || ev.Action == "build-output") {
			if trimmed := strings.TrimRight(ev.Output, "\r\n"); trimmed != "" {
				req.OnLine(trimmed)
			}
		}

		// Go 1.24+ structured build events.
		switch ev.Action {
		case "build-output":
			imp := strings.TrimSpace(ev.ImportPath)
			if imp == "" {
				imp = strings.TrimSpace(ev.Package)
			}
			if !buildSeen[imp] {
				buildSeen[imp] = true
				buildOrder = append(buildOrder, imp)
				buildOutputs[imp] = &strings.Builder{}
			}
			buildOutputs[imp].WriteString(ev.Output)
			continue
		case "build-fail":
			imp := strings.TrimSpace(ev.ImportPath)
			if imp == "" {
				imp = strings.TrimSpace(ev.Package)
			}
			if imp == "" {
				imp = strings.TrimSpace(ev.FailedBuild)
			}
			recordFailedBuild(imp)
			continue
		}

		if ev.Test == "" {
			pkgName := strings.TrimSpace(ev.Package)
			if pkgName == "" {
				pkgName = strings.TrimSpace(ev.ImportPath)
			}
			switch ev.Action {
			case "output":
				if pkgName != "" {
					if !pkgSeen[pkgName] {
						pkgSeen[pkgName] = true
						pkgOrder = append(pkgOrder, pkgName)
						pkgOutputs[pkgName] = &strings.Builder{}
					}
					pkgOutputs[pkgName].WriteString(ev.Output)
				} else if ev.Output != "" {
					unattributedPkgErrs.WriteString(ev.Output)
				}
			case "fail":
				if pkgName != "" {
					pkgFailed[pkgName] = true
					addFailedPkg(pkgName)
				}
				if fb := strings.TrimSpace(ev.FailedBuild); fb != "" {
					recordFailedBuild(fb)
				}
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
			if ev.Action == "fail" && strings.TrimSpace(ev.Package) != "" {
				pkgHasFailedTest[strings.TrimSpace(ev.Package)] = true
			}
			results[k] = &TestCaseResult{
				Package: ev.Package,
				Name:    ev.Test,
				Status:  ev.Action,
				Elapsed: ev.Elapsed,
			}
		}
	}
	if err := sc.Err(); err != nil {
		report.Truncated = true
		nonJSONErrs.WriteString(fmt.Sprintf("test output scan truncated: %v\n", err))
		_, _ = io.Copy(io.Discard, stdoutPipe)
	}
	waitErr := cmd.Wait()
	// Guarantee zero surviving descendant test binaries (e.g. compiled `*.test`
	// processes) in the process group before returning or releasing caller locks.
	var pgWaitErr error
	if getDrift() != nil || cmdCtx.Err() != nil {
		pgWaitErr = pg.KillAndWait(5 * time.Second)
	} else {
		pgWaitErr = pg.WaitExitedOrKill(5 * time.Second)
	}
	stopWatcher()
	if dirWatch != nil {
		if watchErr := dirWatch.DrainCheck(); watchErr != nil {
			recordDrift(watchErr)
		}
		dirWatch.Close()
	}
	if dirGuard != nil && getDrift() == nil {
		if driftErr := dirGuard(); driftErr != nil {
			recordDrift(driftErr)
		}
	}
	if pgWaitErr != nil {
		pgWaitErr = fmt.Errorf("%w: %v", ErrProcessGroupCleanupFailed, pgWaitErr)
		msg := fmt.Sprintf("test process group cleanup did not finish: %v", pgWaitErr)
		report.SnapshotIncomplete = true
		if !slices.Contains(report.SnapshotWarnings, msg) {
			report.SnapshotWarnings = append(report.SnapshotWarnings, msg)
		}
		if strings.TrimSpace(report.BuildErr) == "" {
			report.BuildErr = msg
		} else if !strings.Contains(report.BuildErr, msg) {
			report.BuildErr = msg + "\n" + report.BuildErr
		}
		if strings.TrimSpace(report.ExitErr) == "" {
			report.ExitErr = msg
		}
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			report.ExitCode = exitErr.ExitCode()
		}
		report.ExitErr = waitErr.Error()
	}

	if coverFile != "" {
		if data, rErr := os.ReadFile(coverFile); rErr == nil {
			covMap, pct := ParseCoverProfile(string(data))
			report.Coverage = covMap
			report.CoveragePct = pct
		}
	}

	var unfinishedParts []string
	for _, k := range order {
		tc, ok := results[k]
		if !ok {
			if waitErr != nil {
				if out := strings.TrimSpace(outputs[k].String()); out != "" {
					unfinishedParts = append(unfinishedParts, out)
				}
			}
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

	var buildParts []string
	if hasBuildFail {
		matched := false
		for _, imp := range buildOrder {
			if len(failedBuildPaths) > 0 && !failedBuildPaths[imp] {
				continue
			}
			if out := strings.TrimSpace(buildOutputs[imp].String()); out != "" {
				buildParts = append(buildParts, out)
				matched = true
			}
		}
		if !matched {
			for _, imp := range buildOrder {
				if out := strings.TrimSpace(buildOutputs[imp].String()); out != "" {
					buildParts = append(buildParts, out)
					matched = true
				}
			}
		}
		if !matched && len(failedBuildOrder) > 0 {
			buildParts = append(buildParts, "build failed: "+strings.Join(failedBuildOrder, ", "))
		}
	}

	var pkgFailParts []string
	for _, pkgName := range pkgOrder {
		if pkgFailed[pkgName] && !pkgHasFailedTest[pkgName] {
			if out := strings.TrimSpace(pkgOutputs[pkgName].String()); out != "" {
				pkgFailParts = append(pkgFailParts, out)
			}
		}
	}

	ctxErr := ctx.Err()
	if ctxErr != nil {
		report.ExitErr = ctxErr.Error()
	}

	var errParts []string
	errParts = append(errParts, buildParts...)
	errParts = append(errParts, pkgFailParts...)
	if report.Failed == 0 {
		errParts = append(errParts, unfinishedParts...)
	}

	hasNonCaseFailure := hasBuildFail || len(pkgFailParts) > 0 || report.Truncated ||
		(report.Failed == 0 && (waitErr != nil || ctxErr != nil || len(report.FailedPackages) > 0))
	if hasNonCaseFailure {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			errParts = append(errParts, s)
		}
		if s := strings.TrimSpace(nonJSONErrs.String()); s != "" {
			errParts = append(errParts, s)
		}
		if s := strings.TrimSpace(unattributedPkgErrs.String()); s != "" {
			errParts = append(errParts, s)
		}
	}

	if len(errParts) > 0 {
		report.BuildErr = strings.Join(errParts, "\n")
	} else if report.Failed == 0 && (waitErr != nil || ctxErr != nil || len(report.FailedPackages) > 0 || report.Truncated) {
		switch {
		case report.ExitErr != "":
			report.BuildErr = report.ExitErr
		case len(report.FailedPackages) > 0:
			report.BuildErr = "failed packages: " + strings.Join(report.FailedPackages, ", ")
		case report.Truncated:
			report.BuildErr = "test output truncated"
		}
	}

	if !report.HasFailure() && report.Passed == 0 {
		report.NoTests = true
	}

	if driftErr := getDrift(); driftErr != nil {
		msg := driftErr.Error()
		report.SnapshotIncomplete = true
		if !slices.Contains(report.SnapshotWarnings, msg) {
			report.SnapshotWarnings = append(report.SnapshotWarnings, msg)
		}
		if strings.TrimSpace(report.BuildErr) == "" {
			report.BuildErr = msg
		} else if !strings.Contains(report.BuildErr, msg) {
			report.BuildErr = msg + "\n" + report.BuildErr
		}
		if strings.TrimSpace(report.ExitErr) == "" {
			report.ExitErr = msg
		}
		return report, driftErr
	}

	if ctxErr != nil {
		return report, ctxErr
	}
	if pgWaitErr != nil {
		return report, pgWaitErr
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
	key := rootDir
	if key == "" {
		key = "."
	}
	if abs, err := filepath.Abs(key); err == nil && abs != "" {
		key = abs
	}
	// Resolve symlinks to canonical physical directory WITHOUT trimming spaces
	// so sibling projects like ".../app" and ".../app " always partition into
	// distinct snapshot directories while symlink aliases to the same physical
	// directory share one.
	if resolved, err := filepath.EvalSymlinks(key); err == nil && resolved != "" {
		key = resolved
	}
	key = filepath.Clean(key)
	sum := sha256.Sum256([]byte(key))
	hash16 := fmt.Sprintf("%x", sum[:8])
	return filepath.Join(os.TempDir(), "gode-pprof-snapshots", hash16)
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

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out
}

func runCommandInDirWithGuard(ctx context.Context, dir string, combineStderr bool, bin string, args ...string) ([]byte, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dirGuard := testDirIdentityGuardFromContext(ctx)
	watchTargets := testDirWatchTargetsFromContext(ctx)

	if dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			return nil, nil, wrapDirIdentityDriftErr(driftErr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}

	needEventWatch := dirGuard != nil || len(watchTargets) > 0
	if needEventWatch && len(watchTargets) == 0 {
		if defTarget := defaultWatchTargetForDir(dir); defTarget.RawDir != "" || defTarget.CanonDir != "" {
			watchTargets = []DirWatchTarget{defTarget}
		}
	}

	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := exec.CommandContext(cmdCtx, bin, args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	ConfigureProcessGroup(cmd)

	var stdoutBuf lockedBuffer
	var stderrBuf lockedBuffer
	if combineStderr {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stdoutBuf
	} else {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
	}

	var dirWatch *DirEventWatch
	if needEventWatch {
		var watchErr error
		dirWatch, watchErr = StartDirEventWatchMulti(watchTargets)
		if watchErr != nil {
			return nil, nil, wrapDirIdentityDriftErr(fmt.Errorf("arm directory event watch: %w", watchErr))
		}
		defer dirWatch.Close()
	}

	if dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			return nil, nil, wrapDirIdentityDriftErr(driftErr)
		}
	}
	if dirWatch != nil {
		if driftErr := dirWatch.WaitPending(); driftErr != nil {
			return nil, nil, wrapDirIdentityDriftErr(driftErr)
		}
		if driftErr := dirWatch.Drifted(); driftErr != nil {
			return nil, nil, wrapDirIdentityDriftErr(driftErr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}

	if startErr := cmd.Start(); startErr != nil {
		if dirWatch != nil {
			if driftErr := dirWatch.DrainCheck(); driftErr != nil {
				return stdoutBuf.Bytes(), stderrBuf.Bytes(), wrapDirIdentityDriftErr(driftErr)
			}
		}
		if dirGuard != nil {
			if driftErr := dirGuard(); driftErr != nil {
				return stdoutBuf.Bytes(), stderrBuf.Bytes(), wrapDirIdentityDriftErr(driftErr)
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return stdoutBuf.Bytes(), stderrBuf.Bytes(), ctxErr
		}
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), startErr
	}

	pg := AttachProcessGroup(cmd)
	defer pg.Close()

	var (
		driftMu       sync.Mutex
		detectedDrift error
		watchStop     chan struct{}
		watchStopOnce sync.Once
		watchWG       sync.WaitGroup
	)
	recordDrift := func(err error) {
		if err == nil {
			return
		}
		driftMu.Lock()
		if detectedDrift == nil {
			detectedDrift = wrapDirIdentityDriftErr(err)
		}
		driftMu.Unlock()
		_ = pg.Kill()
		cmdCancel()
	}
	getDrift := func() error {
		driftMu.Lock()
		defer driftMu.Unlock()
		return detectedDrift
	}

	if dirWatch != nil {
		if driftErr := dirWatch.Drifted(); driftErr != nil {
			recordDrift(driftErr)
		}
	}
	if dirGuard != nil && getDrift() == nil {
		if driftErr := dirGuard(); driftErr != nil {
			recordDrift(driftErr)
		}
	}
	if getDrift() == nil {
		stopCh := make(chan struct{})
		watchStop = stopCh
		if dirWatch != nil {
			watchWG.Add(1)
			go func(ch <-chan struct{}) {
				defer watchWG.Done()
				evCh := dirWatch.Events()
				for {
					select {
					case <-ch:
						return
					case <-cmdCtx.Done():
						_ = pg.Kill()
						return
					case evErr := <-evCh:
						if evErr != nil {
							recordDrift(evErr)
							return
						}
					}
				}
			}(stopCh)
		}
		if dirGuard != nil {
			watchWG.Add(1)
			go func(ch <-chan struct{}) {
				defer watchWG.Done()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-ch:
						return
					case <-cmdCtx.Done():
						_ = pg.Kill()
						return
					case <-ticker.C:
						if driftErr := dirGuard(); driftErr != nil {
							recordDrift(driftErr)
							return
						}
					}
				}
			}(stopCh)
		} else if dirWatch == nil {
			watchWG.Add(1)
			go func(ch <-chan struct{}) {
				defer watchWG.Done()
				select {
				case <-ch:
				case <-cmdCtx.Done():
					_ = pg.Kill()
				}
			}(stopCh)
		}
	}
	stopWatcher := func() {
		watchStopOnce.Do(func() {
			if watchStop != nil {
				close(watchStop)
				watchWG.Wait()
			}
		})
	}
	defer stopWatcher()

	waitErr := cmd.Wait()
	var pgWaitErr error
	if getDrift() != nil || cmdCtx.Err() != nil {
		pgWaitErr = pg.KillAndWait(5 * time.Second)
	} else {
		pgWaitErr = pg.WaitExitedOrKill(5 * time.Second)
	}
	stopWatcher()
	if dirWatch != nil {
		if watchErr := dirWatch.DrainCheck(); watchErr != nil {
			recordDrift(watchErr)
		}
		dirWatch.Close()
	}
	if dirGuard != nil && getDrift() == nil {
		if driftErr := dirGuard(); driftErr != nil {
			recordDrift(driftErr)
		}
	}

	stdout := stdoutBuf.Bytes()
	stderr := stderrBuf.Bytes()
	if driftErr := getDrift(); driftErr != nil {
		return stdout, stderr, driftErr
	}
	if pgWaitErr != nil {
		return stdout, stderr, fmt.Errorf("%w: %v", ErrProcessGroupCleanupFailed, pgWaitErr)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return stdout, stderr, ctxErr
	}
	return stdout, stderr, waitErr
}

// RunCommandInDirWithGuard runs bin with args in dir inside an isolated OS
// process group guarded by any TestDirIdentityGuard and TestDirWatchTarget
// attached to ctx, returning combined stdout/stderr output. On context
// cancellation or physical directory/Git identity drift, it kills the entire
// process group and waits for every descendant process to exit before
// returning.
func RunCommandInDirWithGuard(ctx context.Context, dir, bin string, args ...string) ([]byte, error) {
	out, _, err := runCommandInDirWithGuard(ctx, dir, true, bin, args...)
	return out, err
}

func runCombinedOutputInProcessGroup(ctx context.Context, dir, bin string, args ...string) ([]byte, error) {
	return RunCommandInDirWithGuard(ctx, dir, bin, args...)
}

// RunProfile captures a pprof profile (via `go test -bench` or live URL), persists the
// `.prof` snapshot in the per-workspace cache, parses Top-N hotspots, and builds the
// best-effort flamegraph tree.
func RunProfile(ctx context.Context, rootDir string, req ProfileRequest) (*ProfileReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = "cpu"
	}

	dirGuard := testDirIdentityGuardFromContext(ctx)
	watchTargets := testDirWatchTargetsFromContext(ctx)
	if dirGuard != nil {
		if driftErr := dirGuard(); driftErr != nil {
			return nil, wrapDirIdentityDriftErr(driftErr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	needEventWatch := dirGuard != nil || len(watchTargets) > 0
	if needEventWatch && len(watchTargets) == 0 {
		if defTarget := defaultWatchTargetForDir(rootDir); defTarget.RawDir != "" || defTarget.CanonDir != "" {
			watchTargets = []DirWatchTarget{defTarget}
		}
	}

	// Keep a span-wide kernel watch armed across the entire profile workflow
	// (benchmark capture + pprof -top + pprof -raw + gaps between subprocesses)
	// so even a sub-millisecond swap between steps fails closed immediately.
	profCtx, profCancel := context.WithCancel(ctx)
	defer profCancel()

	var (
		outerWatch     *DirEventWatch
		outerDriftMu   sync.Mutex
		outerDriftErr  error
		outerStopCh    chan struct{}
		outerStopOnce  sync.Once
		outerWatcherWG sync.WaitGroup
	)
	recordOuterDrift := func(err error) {
		if err == nil {
			return
		}
		outerDriftMu.Lock()
		if outerDriftErr == nil {
			outerDriftErr = wrapDirIdentityDriftErr(err)
		}
		outerDriftMu.Unlock()
		profCancel()
	}
	getOuterDrift := func() error {
		outerDriftMu.Lock()
		defer outerDriftMu.Unlock()
		return outerDriftErr
	}
	if needEventWatch {
		var watchErr error
		outerWatch, watchErr = StartDirEventWatchMulti(watchTargets)
		if watchErr != nil {
			return nil, wrapDirIdentityDriftErr(fmt.Errorf("arm profile directory event watch: %w", watchErr))
		}
		defer outerWatch.Close()
		if driftErr := outerWatch.Drifted(); driftErr != nil {
			return nil, wrapDirIdentityDriftErr(driftErr)
		}
		if dirGuard != nil {
			if driftErr := dirGuard(); driftErr != nil {
				return nil, wrapDirIdentityDriftErr(driftErr)
			}
		}
		outerStopCh = make(chan struct{})
		outerWatcherWG.Add(1)
		go func(ch <-chan struct{}) {
			defer outerWatcherWG.Done()
			evCh := outerWatch.Events()
			for {
				select {
				case <-ch:
					return
				case <-profCtx.Done():
					return
				case evErr := <-evCh:
					if evErr != nil {
						recordOuterDrift(evErr)
						return
					}
				}
			}
		}(outerStopCh)
	}
	stopOuterWatch := func() error {
		outerStopOnce.Do(func() {
			if outerStopCh != nil {
				close(outerStopCh)
				outerWatcherWG.Wait()
			}
			if outerWatch != nil {
				if watchErr := outerWatch.DrainCheck(); watchErr != nil {
					recordOuterDrift(watchErr)
				}
				outerWatch.Close()
			}
		})
		return getOuterDrift()
	}
	defer func() { _ = stopOuterWatch() }()

	checkDriftNow := func() error {
		if dErr := getOuterDrift(); dErr != nil {
			return dErr
		}
		if outerWatch != nil {
			if dErr := outerWatch.WaitPending(); dErr != nil {
				recordOuterDrift(dErr)
				return getOuterDrift()
			}
			if dErr := outerWatch.Drifted(); dErr != nil {
				recordOuterDrift(dErr)
				return getOuterDrift()
			}
		}
		if dirGuard != nil {
			if dErr := dirGuard(); dErr != nil {
				recordOuterDrift(dErr)
				return getOuterDrift()
			}
		}
		return nil
	}

	var pprofSource string
	var target string
	var createdProfFile string
	cleanupCreatedProf := func() {
		if createdProfFile != "" {
			_ = os.Remove(createdProfFile)
			createdProfFile = ""
		}
	}

	if strings.TrimSpace(req.URL) != "" {
		origURL := strings.TrimSpace(req.URL)
		if strings.HasPrefix(origURL, "-") {
			return nil, fmt.Errorf("invalid profile source %q", origURL)
		}
		target = origURL
		pprofSource = origURL

		// Best-effort persist fetched profile locally so diff/flamegraph reuse one capture.
		if profFile, err := allocateProfileSnapshotPath(rootDir, kind, time.Now()); err == nil {
			if _, saveErr := runCombinedOutputInProcessGroup(profCtx, rootDir, "go", "tool", "pprof", "-proto", "-output="+profFile, origURL); saveErr == nil {
				if info, statErr := os.Stat(profFile); statErr == nil && info.Size() > 0 {
					pprofSource = profFile
					createdProfFile = profFile
					pruneProfileSnapshots(filepath.Dir(profFile), maxProfileSnapshots)
				} else {
					_ = os.Remove(profFile)
				}
			} else {
				_ = os.Remove(profFile)
				if dErr := checkDriftNow(); dErr != nil {
					return nil, dErr
				}
				if errors.Is(saveErr, ErrDirIdentityDrifted) {
					return nil, saveErr
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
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

		if dErr := checkDriftNow(); dErr != nil {
			return nil, dErr
		}
		profFile, err := allocateProfileSnapshotPath(rootDir, kind, time.Now())
		if err != nil {
			return nil, err
		}
		createdProfFile = profFile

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

		out, err := runCombinedOutputInProcessGroup(profCtx, rootDir, "go", args...)
		if dErr := checkDriftNow(); dErr != nil {
			cleanupCreatedProf()
			return nil, dErr
		}
		if err != nil {
			cleanupCreatedProf()
			if errors.Is(err, ErrDirIdentityDrifted) || errors.Is(err, ErrProcessGroupCleanupFailed) {
				return nil, err
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("profile run failed: %w\n%s", err, strings.TrimSpace(string(out)))
		}
		if info, statErr := os.Stat(profFile); statErr != nil || info.Size() == 0 {
			cleanupCreatedProf()
			return nil, fmt.Errorf("no profile samples generated for %q in %s\n%s", kind, pkg, strings.TrimSpace(string(out)))
		}
		pruneProfileSnapshots(filepath.Dir(profFile), maxProfileSnapshots)
		pprofSource = profFile
		target = profFile
	}

	if dErr := checkDriftNow(); dErr != nil {
		cleanupCreatedProf()
		return nil, dErr
	}
	pprofOut, err := runCombinedOutputInProcessGroup(profCtx, rootDir, "go", "tool", "pprof", "-top", "-lines", "-nodecount=25", pprofSource)
	if dErr := checkDriftNow(); dErr != nil {
		cleanupCreatedProf()
		return nil, dErr
	}
	if err != nil {
		cleanupCreatedProf()
		if errors.Is(err, ErrDirIdentityDrifted) || errors.Is(err, ErrProcessGroupCleanupFailed) {
			return nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("go tool pprof failed: %w\n%s", err, strings.TrimSpace(string(pprofOut)))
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

	// Best-effort flamegraph generation executed inside the same guarded process
	// group so drift or cancellation during `-raw` immediately aborts.
	if rawOut, _, rawErr := runCommandInDirWithGuard(profCtx, rootDir, false, "go", "tool", "pprof", "-raw", pprofSource); rawErr == nil {
		if fg, fgErr := ParsePprofRaw(string(rawOut), false); fgErr == nil && fg != nil {
			report.FlameRoot = fg.Root
			report.FlameSampleType = fg.SampleType
			report.FlameSampleUnit = fg.SampleUnit
		}
	} else {
		if dErr := checkDriftNow(); dErr != nil {
			cleanupCreatedProf()
			return nil, dErr
		}
		if errors.Is(rawErr, ErrDirIdentityDrifted) || errors.Is(rawErr, ErrProcessGroupCleanupFailed) {
			cleanupCreatedProf()
			return nil, rawErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			cleanupCreatedProf()
			return nil, ctxErr
		}
	}

	if dErr := stopOuterWatch(); dErr != nil {
		cleanupCreatedProf()
		return nil, dErr
	}
	if dirGuard != nil {
		if dErr := dirGuard(); dErr != nil {
			cleanupCreatedProf()
			return nil, wrapDirIdentityDriftErr(dErr)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		cleanupCreatedProf()
		return nil, ctxErr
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
