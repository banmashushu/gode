package gotools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// FlameNode represents a single aggregated frame in a call-stack flamegraph tree.
type FlameNode struct {
	Name     string       `json:"name"`          // full pkg.Func name
	Short    string       `json:"short"`         // short display name (e.g. pkg.Func without full import path)
	Pkg      string       `json:"pkg,omitempty"` // package path for stable color hashing & stdlib detection
	File     string       `json:"file,omitempty"`
	Line     int          `json:"line,omitempty"`
	Self     int64        `json:"self"`           // self sample value (magnitude in diff mode)
	Total    int64        `json:"total"`          // inclusive sample value (Self + children Total)
	Diff     int64        `json:"diff,omitempty"` // signed delta in diff mode (+slower/-faster)
	SelfDiff int64        `json:"self_diff,omitempty"`
	IsStdlib bool         `json:"is_stdlib,omitempty"`
	Children []*FlameNode `json:"children,omitempty"` // sorted deterministically by Name
}

// FlameGraph holds the parsed flamegraph tree and profile sample metadata.
type FlameGraph struct {
	Root       *FlameNode `json:"root"`
	SampleType string     `json:"sample_type,omitempty"` // e.g. "cpu/nanoseconds" or "alloc_space/bytes"
	SampleUnit string     `json:"sample_unit,omitempty"` // e.g. "ns", "bytes", "count"
	Total      int64      `json:"total"`
	MaxDepth   int        `json:"max_depth"` // max call-stack depth beneath synthetic root (0 when empty)
	IsDiff     bool       `json:"is_diff,omitempty"`
}

type pprofRawSample struct {
	value  int64
	locIDs []uint64
}

type pprofRawFrame struct {
	name string
	file string
	line int
}

// BuildFlamegraph invokes `go tool pprof -raw <profPath>` inside a guarded OS
// process group and builds a FlameGraph tree.
func BuildFlamegraph(ctx context.Context, rootDir, profPath string) (*FlameGraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	profPath = strings.TrimSpace(profPath)
	if profPath == "" || strings.HasPrefix(profPath, "-") {
		return nil, fmt.Errorf("invalid profile path %q", profPath)
	}
	stdout, stderr, err := runCommandInDirWithGuard(ctx, rootDir, false, "go", "tool", "pprof", "-raw", profPath)
	if err != nil {
		if errors.Is(err, ErrDirIdentityDrifted) || errors.Is(err, ErrProcessGroupCleanupFailed) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		errDetail := strings.TrimSpace(string(stderr))
		if errDetail == "" {
			errDetail = strings.TrimSpace(string(stdout))
		}
		return nil, fmt.Errorf("go tool pprof -raw failed: %v\n%s", err, errDetail)
	}
	return ParsePprofRaw(string(stdout), false)
}

// BuildProfileDiff invokes `go tool pprof -diff_base=<baseProfPath> -raw <currProfPath>`
// inside a guarded OS process group and returns a signed differential FlameGraph (+slower / -faster).
func BuildProfileDiff(ctx context.Context, rootDir, baseProfPath, currProfPath string) (*FlameGraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseProfPath = strings.TrimSpace(baseProfPath)
	currProfPath = strings.TrimSpace(currProfPath)
	if baseProfPath == "" || strings.HasPrefix(baseProfPath, "-") {
		return nil, fmt.Errorf("invalid base profile path %q", baseProfPath)
	}
	if currProfPath == "" || strings.HasPrefix(currProfPath, "-") {
		return nil, fmt.Errorf("invalid current profile path %q", currProfPath)
	}
	stdout, stderr, err := runCommandInDirWithGuard(ctx, rootDir, false, "go", "tool", "pprof", "-diff_base="+baseProfPath, "-raw", currProfPath)
	if err != nil {
		if errors.Is(err, ErrDirIdentityDrifted) || errors.Is(err, ErrProcessGroupCleanupFailed) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		errDetail := strings.TrimSpace(string(stderr))
		if errDetail == "" {
			errDetail = strings.TrimSpace(string(stdout))
		}
		return nil, fmt.Errorf("go tool pprof -diff_base -raw failed: %v\n%s", err, errDetail)
	}
	return ParsePprofRaw(string(stdout), true)
}

// ParsePprofRaw parses `go tool pprof -raw` text output into a FlameGraph.
// When isDiff is true, signed sample deltas are aggregated into Diff/SelfDiff
// while Self/Total store non-negative magnitudes so both regressions and speedups
// render cleanly with invariant Total == Self + sum(child.Total).
func ParsePprofRaw(raw string, isDiff bool) (*FlameGraph, error) {
	const (
		secHeader = iota
		secSamples
		secLocations
		secMappings
	)

	section := secHeader
	var sampleTypes []string
	sampleIdx := -1
	var sampleTypeName string
	var samples []pprofRawSample
	locations := make(map[uint64][]pprofRawFrame)
	var currentLocID uint64
	sawSection := false

	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}

		// Detect top-level section transitions.
		switch {
		case trim == "Samples:" || trim == "Samples":
			section = secSamples
			sawSection = true
			continue
		case trim == "Locations" || trim == "Locations:":
			section = secLocations
			currentLocID = 0
			sawSection = true
			continue
		case trim == "Mappings" || trim == "Mappings:":
			section = secMappings
			currentLocID = 0
			sawSection = true
			continue
		}

		switch section {
		case secHeader:
			// Also support optional "SampleType: ..." header if present.
			if strings.HasPrefix(trim, "SampleType:") && len(sampleTypes) == 0 {
				hdr := strings.TrimSpace(strings.TrimPrefix(trim, "SampleType:"))
				if hdr != "" {
					sampleTypes, sampleIdx, sampleTypeName = parseSampleTypeHeader(hdr)
				}
			}

		case secSamples:
			if len(sampleTypes) == 0 {
				sampleTypes, sampleIdx, sampleTypeName = parseSampleTypeHeader(trim)
				continue
			}
			if sample, ok := parsePprofSampleLine(trim, sampleIdx); ok {
				if sample.value != 0 {
					samples = append(samples, sample)
				}
			}

		case secLocations:
			if locID, frame, hasFrame, isNew := parsePprofLocationLine(trim); isNew {
				currentLocID = locID
				if hasFrame {
					locations[locID] = append(locations[locID], frame)
				} else if _, exists := locations[locID]; !exists {
					locations[locID] = nil
				}
			} else if currentLocID != 0 {
				// Indented continuation line represents an outer (caller) frame inlined at currentLocID.
				if frame, ok := parsePprofFrameSpec(trim); ok {
					locations[currentLocID] = append(locations[currentLocID], frame)
				}
			}
		}
	}

	if !sawSection && strings.TrimSpace(raw) != "" {
		return nil, fmt.Errorf("unrecognized pprof -raw output: missing Samples/Locations sections")
	}

	root := &FlameNode{
		Name:  "root",
		Short: "root",
	}

	type nodeChildren map[string]*FlameNode
	childIndex := make(map[*FlameNode]nodeChildren)

	getOrCreateChild := func(parent *FlameNode, frame pprofRawFrame) *FlameNode {
		m, ok := childIndex[parent]
		if !ok {
			m = make(nodeChildren)
			childIndex[parent] = m
		}
		if existing, found := m[frame.name]; found {
			if existing.File == "" && frame.file != "" {
				existing.File = frame.file
				existing.Line = frame.line
			}
			return existing
		}
		pkg, short, isStd := parseGoSymbolName(frame.name)
		ch := &FlameNode{
			Name:     frame.name,
			Short:    short,
			Pkg:      pkg,
			File:     frame.file,
			Line:     frame.line,
			IsStdlib: isStd,
		}
		m[frame.name] = ch
		parent.Children = append(parent.Children, ch)
		return ch
	}

	for _, s := range samples {
		if !isDiff && s.value <= 0 {
			continue
		}
		// Expand locations leaf-to-root: locIDs[0] is leaf, and within each location
		// frames[0] is innermost (inlined callee) while frames[len-1] is outermost caller.
		var leafToRoot []pprofRawFrame
		for _, id := range s.locIDs {
			frames := locations[id]
			if len(frames) == 0 {
				leafToRoot = append(leafToRoot, pprofRawFrame{name: fmt.Sprintf("<loc:%d>", id)})
				continue
			}
			leafToRoot = append(leafToRoot, frames...)
		}
		if len(leafToRoot) == 0 {
			if isDiff {
				root.SelfDiff += s.value
			} else {
				root.Self += s.value
			}
			continue
		}

		// Walk root -> leaf by traversing leafToRoot in reverse.
		cur := root
		for i := len(leafToRoot) - 1; i >= 0; i-- {
			cur = getOrCreateChild(cur, leafToRoot[i])
		}
		if isDiff {
			cur.SelfDiff += s.value
		} else {
			cur.Self += s.value
		}
	}

	maxDepth := finalizeFlameNode(root, isDiff, 0)

	return &FlameGraph{
		Root:       root,
		SampleType: sampleTypeName,
		SampleUnit: sampleUnitFromType(sampleTypeName),
		Total:      root.Total,
		MaxDepth:   maxDepth,
		IsDiff:     isDiff,
	}, nil
}

func finalizeFlameNode(node *FlameNode, isDiff bool, depth int) int {
	if isDiff {
		node.Self = absInt64(node.SelfDiff)
		node.Diff = node.SelfDiff
		node.Total = node.Self
	} else {
		node.Total = node.Self
	}

	maxDepth := depth
	kept := node.Children[:0]
	for _, ch := range node.Children {
		chDepth := finalizeFlameNode(ch, isDiff, depth+1)
		if isDiff {
			// Prune zero-change subtrees that cancelled out completely in diff mode.
			if ch.Total == 0 && ch.Diff == 0 {
				continue
			}
			node.Diff += ch.Diff
			node.Total += ch.Total
		} else {
			if ch.Total == 0 {
				continue
			}
			node.Total += ch.Total
		}
		kept = append(kept, ch)
		if chDepth > maxDepth {
			maxDepth = chDepth
		}
	}
	if len(kept) == 0 {
		node.Children = nil
	} else {
		sort.Slice(kept, func(i, j int) bool {
			return kept[i].Name < kept[j].Name
		})
		node.Children = kept
	}
	return maxDepth
}

func parseSampleTypeHeader(line string) (types []string, selectedIdx int, selectedType string) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return nil, -1, ""
	}
	types = make([]string, len(fields))
	selectedIdx = len(fields) - 1
	for i, f := range fields {
		if strings.HasSuffix(f, "[dflt]") {
			f = strings.TrimSuffix(f, "[dflt]")
			selectedIdx = i
		}
		types[i] = f
	}
	selectedType = types[selectedIdx]
	return types, selectedIdx, selectedType
}

func sampleUnitFromType(sampleType string) string {
	unit := ""
	if idx := strings.LastIndexByte(sampleType, '/'); idx >= 0 {
		unit = strings.ToLower(strings.TrimSpace(sampleType[idx+1:]))
	} else {
		unit = strings.ToLower(strings.TrimSpace(sampleType))
	}
	switch unit {
	case "nanoseconds", "nanosecond", "ns":
		return "ns"
	case "microseconds", "microsecond", "us":
		return "us"
	case "milliseconds", "millisecond", "ms":
		return "ms"
	case "seconds", "second", "s":
		return "s"
	case "bytes", "byte", "b":
		return "bytes"
	case "count", "objects", "":
		return "count"
	default:
		return unit
	}
}

func parsePprofSampleLine(trim string, sampleIdx int) (pprofRawSample, bool) {
	colon := strings.IndexByte(trim, ':')
	if colon <= 0 {
		return pprofRawSample{}, false
	}
	right := strings.TrimSpace(trim[colon+1:])
	// Sample label lines look like `bytes:[270336]` or `pprof::base:[true]`.
	if strings.HasPrefix(right, "[") {
		return pprofRawSample{}, false
	}
	valFields := strings.Fields(trim[:colon])
	if len(valFields) == 0 || sampleIdx < 0 || sampleIdx >= len(valFields) {
		return pprofRawSample{}, false
	}
	vals := make([]int64, len(valFields))
	for i, vf := range valFields {
		v, err := strconv.ParseInt(vf, 10, 64)
		if err != nil {
			return pprofRawSample{}, false
		}
		vals[i] = v
	}

	var locIDs []uint64
	if right != "" {
		locFields := strings.Fields(right)
		locIDs = make([]uint64, 0, len(locFields))
		for _, lf := range locFields {
			id, err := strconv.ParseUint(lf, 10, 64)
			if err != nil {
				return pprofRawSample{}, false
			}
			locIDs = append(locIDs, id)
		}
	}
	return pprofRawSample{
		value:  vals[sampleIdx],
		locIDs: locIDs,
	}, true
}

func parsePprofLocationLine(trim string) (locID uint64, frame pprofRawFrame, hasFrame bool, isNew bool) {
	colon := strings.IndexByte(trim, ':')
	if colon <= 0 {
		return 0, pprofRawFrame{}, false, false
	}
	idStr := strings.TrimSpace(trim[:colon])
	if idStr == "" {
		return 0, pprofRawFrame{}, false, false
	}
	for i := 0; i < len(idStr); i++ {
		if idStr[i] < '0' || idStr[i] > '9' {
			return 0, pprofRawFrame{}, false, false
		}
	}
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return 0, pprofRawFrame{}, false, false
	}

	rest := strings.TrimSpace(trim[colon+1:])
	if rest == "" {
		return id, pprofRawFrame{}, false, true
	}

	// Strip leading address (e.g. "0x104511d04" or "0x0"), optional mapping ("M=1"),
	// and optional folded marker ("[F]").
	var addrTok string
	if tok, after := splitFirstToken(rest); strings.HasPrefix(tok, "0x") || strings.HasPrefix(tok, "0X") {
		addrTok = tok
		rest = after
	}
	for rest != "" {
		tok, after := splitFirstToken(rest)
		if isMappingToken(tok) || tok == "[F]" {
			rest = after
			continue
		}
		break
	}

	if rest == "" {
		if addrTok != "" {
			return id, pprofRawFrame{name: addrTok}, true, true
		}
		return id, pprofRawFrame{}, false, true
	}

	f, ok := parsePprofFrameSpec(rest)
	return id, f, ok, true
}

func isMappingToken(tok string) bool {
	if !strings.HasPrefix(tok, "M=") || len(tok) <= 2 {
		return false
	}
	for i := 2; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

func splitFirstToken(s string) (tok, rest string) {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

func parsePprofFrameSpec(spec string) (pprofRawFrame, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return pprofRawFrame{}, false
	}
	// Strip optional trailing tokens like `s=826` (function start line) and `[F]` (folded).
	for {
		lastSpace := strings.LastIndexAny(s, " \t")
		if lastSpace < 0 {
			break
		}
		tail := strings.TrimSpace(s[lastSpace+1:])
		if tail == "[F]" || isStartLineToken(tail) {
			s = strings.TrimSpace(s[:lastSpace])
			continue
		}
		break
	}
	if s == "" {
		return pprofRawFrame{}, false
	}

	fnName, locSpec := splitFirstToken(s)
	if locSpec == "" {
		return pprofRawFrame{name: fnName}, true
	}

	file, line, ok := parseFileLineCol(locSpec)
	if !ok {
		// No file:line suffix found; treat the whole spec as the symbol name.
		return pprofRawFrame{name: s}, true
	}
	if file == "<unknown>" {
		file = ""
	}
	return pprofRawFrame{
		name: fnName,
		file: file,
		line: line,
	}, true
}

func isStartLineToken(tok string) bool {
	if !strings.HasPrefix(tok, "s=") || len(tok) <= 2 {
		return false
	}
	for i := 2; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

// parseFileLineCol parses `path/file.go:123` or `path/file.go:123:0` (including Windows drive paths).
func parseFileLineCol(loc string) (file string, line int, ok bool) {
	c1 := strings.LastIndexByte(loc, ':')
	if c1 <= 0 {
		return "", 0, false
	}
	n1, err := strconv.Atoi(loc[c1+1:])
	if err != nil || n1 < 0 {
		return "", 0, false
	}
	prefix := loc[:c1]
	// Handle Go pprof's `file.go:line:col` format (e.g. `deflate.go:827:0`).
	if c2 := strings.LastIndexByte(prefix, ':'); c2 > 1 {
		if n2, err2 := strconv.Atoi(prefix[c2+1:]); err2 == nil && n2 >= 0 {
			return prefix[:c2], n2, true
		}
	}
	return prefix, n1, true
}

// parseGoSymbolName extracts package path, short display name, and stdlib flag
// from a Go pprof function name, handling methods, closures, and generic type parameters.
func parseGoSymbolName(name string) (pkg, short string, isStdlib bool) {
	if name == "" {
		return "", "", false
	}
	// Ignore slashes/dots inside generic type argument lists like `pkg.Func[a/b.T]`.
	base := name
	if bracket := strings.IndexByte(name, '['); bracket >= 0 {
		base = name[:bracket]
	}
	lastSlash := strings.LastIndexByte(base, '/')
	afterSlash := base[lastSlash+1:]
	firstDot := strings.IndexByte(afterSlash, '.')
	if firstDot <= 0 {
		return "", name, false
	}
	pkg = base[:lastSlash+1+firstDot]
	short = name[lastSlash+1:]

	if pkg == "main" {
		return pkg, short, false
	}
	firstSeg := pkg
	if slash := strings.IndexByte(pkg, '/'); slash >= 0 {
		firstSeg = pkg[:slash]
	}
	isStdlib = firstSeg != "" && !strings.Contains(firstSeg, ".")
	return pkg, short, isStdlib
}

// FormatFlameValue formats a sample value according to its unit ("ns", "bytes", "count", etc.).
func FormatFlameValue(val int64, unit string) string {
	sign := ""
	v := float64(val)
	if val < 0 {
		sign = "-"
		v = -v
	}

	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "ns", "nanoseconds", "nanosecond":
		return formatDurationNS(sign, v)
	case "us", "microseconds", "microsecond":
		return formatDurationNS(sign, v*1e3)
	case "ms", "milliseconds", "millisecond":
		return formatDurationNS(sign, v*1e6)
	case "s", "seconds", "second":
		return formatDurationNS(sign, v*1e9)
	case "bytes", "byte", "b":
		return formatBytes(sign, v)
	default:
		return formatCount(sign, v)
	}
}

func formatDurationNS(sign string, ns float64) string {
	switch {
	case ns == 0:
		return "0ns"
	case ns < 1e3:
		return fmt.Sprintf("%s%.0fns", sign, ns)
	case ns < 1e6:
		return fmt.Sprintf("%s%.1fus", sign, ns/1e3)
	case ns < 1e9:
		return fmt.Sprintf("%s%.1fms", sign, ns/1e6)
	default:
		return fmt.Sprintf("%s%.2fs", sign, ns/1e9)
	}
}

func formatBytes(sign string, b float64) string {
	const (
		kb = 1024.0
		mb = 1024.0 * 1024.0
		gb = 1024.0 * 1024.0 * 1024.0
	)
	switch {
	case b == 0:
		return "0B"
	case b < kb:
		return fmt.Sprintf("%s%.0fB", sign, b)
	case b < mb:
		val := b / kb
		if val >= 100 || math.Abs(val-math.Round(val)) < 0.05 {
			return fmt.Sprintf("%s%.0fKB", sign, val)
		}
		return fmt.Sprintf("%s%.1fKB", sign, val)
	case b < gb:
		return fmt.Sprintf("%s%.1fMB", sign, b/mb)
	default:
		return fmt.Sprintf("%s%.2fGB", sign, b/gb)
	}
}

func formatCount(sign string, c float64) string {
	switch {
	case c == 0:
		return "0"
	case c < 1e3:
		return fmt.Sprintf("%s%.0f", sign, c)
	case c < 1e6:
		return fmt.Sprintf("%s%.1fK", sign, c/1e3)
	case c < 1e9:
		return fmt.Sprintf("%s%.1fM", sign, c/1e6)
	default:
		return fmt.Sprintf("%s%.2fB", sign, c/1e9)
	}
}

// SearchFlameMatchTotal computes the non-overlapping inclusive total and percentage of
// samples matching query (case-insensitive substring over Name/Short/Pkg/File).
// When an ancestor matches, its subtree is not re-counted so matches are never double-counted.
func SearchFlameMatchTotal(root *FlameNode, query string) (matchedTotal int64, pct float64) {
	if root == nil || root.Total <= 0 {
		return 0, 0
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return 0, 0
	}

	var walk func(n *FlameNode) int64
	walk = func(n *FlameNode) int64 {
		if n == nil {
			return 0
		}
		if flameNodeMatches(n, q) {
			return n.Total
		}
		var sum int64
		for _, ch := range n.Children {
			sum += walk(ch)
		}
		return sum
	}

	if root.Name == "root" {
		for _, ch := range root.Children {
			matchedTotal += walk(ch)
		}
	} else {
		matchedTotal = walk(root)
	}

	pct = float64(matchedTotal) * 100.0 / float64(root.Total)
	if pct > 100.0 {
		pct = 100.0
	}
	return matchedTotal, pct
}

func flameNodeMatches(n *FlameNode, lowerQuery string) bool {
	if strings.Contains(strings.ToLower(n.Name), lowerQuery) {
		return true
	}
	if n.Short != "" && strings.Contains(strings.ToLower(n.Short), lowerQuery) {
		return true
	}
	if n.Pkg != "" && strings.Contains(strings.ToLower(n.Pkg), lowerQuery) {
		return true
	}
	if n.File != "" && strings.Contains(strings.ToLower(n.File), lowerQuery) {
		return true
	}
	return false
}

func absInt64(v int64) int64 {
	if v < 0 {
		if v == math.MinInt64 {
			return math.MaxInt64
		}
		return -v
	}
	return v
}
