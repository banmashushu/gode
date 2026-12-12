package deps

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	goProviderID          = "go"
	goProviderDisplayName = "Go Modules"
	goGraphMaxDepth       = 10
	goGraphMaxTotalNodes  = 4096
	goGraphCompactAtNodes = 1024
)

var (
	_ BuildProvider = (*GoProvider)(nil)
	_ VulnChecker   = (*GoProvider)(nil)
	_ DepUpgrader   = (*GoProvider)(nil)
)

// GoProvider implements BuildProvider, VulnChecker, and DepUpgrader for Go modules and go.work workspaces.
type GoProvider struct {
	// EnvOverrides optionally supplies extra environment variables (such as GOPROXY, GOPRIVATE,
	// or GOROOT) merged on top of os.Environ() for every Go toolchain command.
	EnvOverrides func() map[string]string

	// GoBin optionally overrides the "go" executable name or path. Defaults to "go".
	GoBin string

	// GovulncheckBin optionally overrides the "govulncheck" executable name or path.
	// Defaults to "govulncheck".
	GovulncheckBin string
}

// NewGoProvider constructs a GoProvider with default toolchain binaries.
func NewGoProvider() *GoProvider {
	return &GoProvider{}
}

// ID returns "go".
func (p *GoProvider) ID() string {
	return goProviderID
}

// DisplayName returns "Go Modules".
func (p *GoProvider) DisplayName() string {
	return goProviderDisplayName
}

func (p *GoProvider) goBin() string {
	if strings.TrimSpace(p.GoBin) != "" {
		return p.GoBin
	}
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); len(overrides) > 0 {
			if goroot := strings.TrimSpace(overrides["GOROOT"]); goroot != "" {
				goroot = expandHomePath(goroot)
				name := "go"
				if runtime.GOOS == "windows" {
					name = "go.exe"
				}
				candidate := filepath.Join(filepath.Clean(goroot), "bin", name)
				if isExecutableFile(candidate) {
					return candidate
				}
			}
		}
	}
	return "go"
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

func goListModArgs(includeUpdates bool) []string {
	if includeUpdates {
		return []string{"list", "-m", "-u", "-mod=readonly", "-json", "all"}
	}
	return []string{"list", "-m", "-mod=readonly", "-json", "all"}
}

func isGoWorkOnlyModule(mod ModuleDescriptor) bool {
	if filepath.Base(strings.TrimSpace(mod.ManifestPath)) != "go.work" {
		return false
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return true
	}
	return !fileExists(filepath.Join(workDir, "go.mod"))
}

func (p *GoProvider) govulncheckBin() string {
	if strings.TrimSpace(p.GovulncheckBin) != "" {
		return p.GovulncheckBin
	}
	return "govulncheck"
}

// Detect inspects root using a fast pure-Go parser (no external processes) for go.work,
// go.mod, or immediate first-level subdirectories containing go.mod.
func (p *GoProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, false
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	goWorkPath := filepath.Join(cleanRoot, "go.work")
	goModPath := filepath.Join(cleanRoot, "go.mod")

	if fileExists(goWorkPath) {
		ws, err := parseGoWorkDescriptor(cleanRoot, goWorkPath, goModPath)
		if err == nil {
			return []ModuleDescriptor{ws}, true
		}
		if fileExists(goModPath) {
			if mod, modErr := parseGoModDescriptor(cleanRoot, goModPath); modErr == nil {
				return []ModuleDescriptor{mod}, true
			}
		}
		return nil, false
	}

	if fileExists(goModPath) {
		mod, err := parseGoModDescriptor(cleanRoot, goModPath)
		if err != nil {
			return nil, false
		}
		return []ModuleDescriptor{mod}, true
	}

	entries, err := os.ReadDir(cleanRoot)
	if err != nil {
		return nil, false
	}
	var mods []ModuleDescriptor
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if shouldSkipDetectDir(name) {
			continue
		}
		subDir := filepath.Join(cleanRoot, name)
		subGoMod := filepath.Join(subDir, "go.mod")
		if !fileExists(subGoMod) {
			continue
		}
		mod, err := parseGoModDescriptor(subDir, subGoMod)
		if err != nil {
			continue
		}
		mods = append(mods, mod)
	}
	if len(mods) == 0 {
		return nil, false
	}
	sort.Slice(mods, func(i, j int) bool {
		return mods[i].RootDir < mods[j].RootDir
	})
	return mods, true
}

func shouldSkipDetectDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "node_modules", "vendor", "dist", "build", "target", "testdata", "__pycache__":
		return true
	default:
		return false
	}
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

type goModReplace struct {
	OldPath    string
	OldVersion string
	NewPath    string
	NewVersion string
}

type goModInfo struct {
	ModulePath string
	GoVersion  string
	Replaces   []goModReplace
}

type goWorkInfo struct {
	GoVersion string
	UseDirs   []string
}

func parseGoModDescriptor(rootDir, goModPath string) (ModuleDescriptor, error) {
	info, err := parseGoModFile(goModPath)
	if err != nil {
		return ModuleDescriptor{}, err
	}
	name := info.ModulePath
	if name == "" {
		name = filepath.Base(rootDir)
	}
	return ModuleDescriptor{
		ProviderID:   goProviderID,
		DisplayName:  goProviderDisplayName,
		Name:         name,
		Version:      info.GoVersion,
		RootDir:      filepath.Clean(rootDir),
		ManifestPath: filepath.Clean(goModPath),
	}, nil
}

func parseGoWorkDescriptor(rootDir, goWorkPath, rootGoModPath string) (ModuleDescriptor, error) {
	work, err := parseGoWorkFile(goWorkPath)
	if err != nil {
		return ModuleDescriptor{}, err
	}

	seenDirs := make(map[string]struct{})
	children := make([]ModuleDescriptor, 0, len(work.UseDirs))
	for _, rawDir := range work.UseDirs {
		memberDir := rawDir
		if !filepath.IsAbs(memberDir) {
			memberDir = filepath.Join(rootDir, memberDir)
		}
		memberDir = filepath.Clean(memberDir)
		if _, dup := seenDirs[memberDir]; dup {
			continue
		}
		seenDirs[memberDir] = struct{}{}

		memberGoMod := filepath.Join(memberDir, "go.mod")
		if !fileExists(memberGoMod) {
			continue
		}
		child, childErr := parseGoModDescriptor(memberDir, memberGoMod)
		if childErr != nil {
			continue
		}
		children = append(children, child)
	}

	ws := ModuleDescriptor{
		ProviderID:   goProviderID,
		DisplayName:  goProviderDisplayName,
		Name:         filepath.Base(rootDir),
		Version:      work.GoVersion,
		RootDir:      filepath.Clean(rootDir),
		ManifestPath: filepath.Clean(goWorkPath),
		Children:     children,
	}

	// Fallback if go.mod also sits at root and the workspace has no resolved use members yet.
	if fileExists(rootGoModPath) {
		if rootMod, modErr := parseGoModDescriptor(rootDir, rootGoModPath); modErr == nil {
			if ws.Version == "" {
				ws.Version = rootMod.Version
			}
			if _, ok := seenDirs[filepath.Clean(rootDir)]; !ok && len(ws.Children) == 0 {
				ws.Children = append(ws.Children, rootMod)
			}
		}
	}

	return ws, nil
}

func parseGoModFile(path string) (goModInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return goModInfo{}, err
	}
	return parseGoMod(bytes.NewReader(data)), nil
}

func parseGoMod(r io.Reader) goModInfo {
	var info goModInfo
	inReplaceBlock := false

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		toks := tokenizeModLine(scanner.Text())
		if len(toks) == 0 {
			continue
		}

		if inReplaceBlock {
			if toks[0] == ")" {
				inReplaceBlock = false
				continue
			}
			if rep, ok := parseReplaceTokens(toks); ok {
				info.Replaces = append(info.Replaces, rep)
			}
			if toks[len(toks)-1] == ")" {
				inReplaceBlock = false
			}
			continue
		}

		switch toks[0] {
		case "module":
			if len(toks) >= 2 && info.ModulePath == "" {
				info.ModulePath = toks[1]
			}
		case "go":
			if len(toks) >= 2 && info.GoVersion == "" {
				info.GoVersion = toks[1]
			}
		case "replace":
			if len(toks) >= 2 && toks[1] == "(" {
				if len(toks) > 2 && toks[len(toks)-1] == ")" {
					inner := toks[2 : len(toks)-1]
					if rep, ok := parseReplaceTokens(inner); ok {
						info.Replaces = append(info.Replaces, rep)
					}
				} else {
					inReplaceBlock = true
				}
			} else if rep, ok := parseReplaceTokens(toks[1:]); ok {
				info.Replaces = append(info.Replaces, rep)
			}
		}
	}
	return info
}

func parseReplaceTokens(toks []string) (goModReplace, bool) {
	arrow := -1
	for i, t := range toks {
		if t == "=>" {
			arrow = i
			break
		}
	}
	if arrow <= 0 || arrow >= len(toks)-1 {
		return goModReplace{}, false
	}
	left := toks[:arrow]
	right := toks[arrow+1:]
	if len(right) > 0 && right[len(right)-1] == ")" {
		right = right[:len(right)-1]
	}
	if len(left) == 0 || len(right) == 0 {
		return goModReplace{}, false
	}
	rep := goModReplace{
		OldPath: left[0],
		NewPath: right[0],
	}
	if len(left) >= 2 {
		rep.OldVersion = left[1]
	}
	if len(right) >= 2 {
		rep.NewVersion = right[1]
	}
	return rep, true
}

func parseGoWorkFile(path string) (goWorkInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return goWorkInfo{}, err
	}
	return parseGoWork(bytes.NewReader(data)), nil
}

func parseGoWork(r io.Reader) goWorkInfo {
	var info goWorkInfo
	inUseBlock := false

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		toks := tokenizeModLine(scanner.Text())
		if len(toks) == 0 {
			continue
		}

		if inUseBlock {
			if toks[0] == ")" {
				inUseBlock = false
				continue
			}
			for _, t := range toks {
				if t == ")" {
					inUseBlock = false
					break
				}
				if t != "(" {
					info.UseDirs = append(info.UseDirs, t)
				}
			}
			continue
		}

		switch toks[0] {
		case "go":
			if len(toks) >= 2 && info.GoVersion == "" {
				info.GoVersion = toks[1]
			}
		case "use":
			if len(toks) >= 2 && toks[1] == "(" {
				closed := false
				for _, t := range toks[2:] {
					if t == ")" {
						closed = true
						break
					}
					info.UseDirs = append(info.UseDirs, t)
				}
				if !closed {
					inUseBlock = true
				}
			} else if len(toks) >= 2 {
				info.UseDirs = append(info.UseDirs, toks[1])
			}
		}
	}
	return info
}

func tokenizeModLine(line string) []string {
	var toks []string
	n := len(line)
	i := 0
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}
		// Strip line comments.
		if line[i] == '/' && i+1 < n && line[i+1] == '/' {
			break
		}
		if line[i] == '(' || line[i] == ')' {
			toks = append(toks, line[i:i+1])
			i++
			continue
		}
		if line[i] == '"' {
			start := i
			i++
			for i < n {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					break
				}
				i++
			}
			raw := line[start:i]
			if unq, err := strconv.Unquote(raw); err == nil {
				toks = append(toks, unq)
			} else {
				toks = append(toks, strings.Trim(raw, `"`))
			}
			continue
		}
		if line[i] == '`' {
			start := i + 1
			i++
			for i < n && line[i] != '`' {
				i++
			}
			toks = append(toks, line[start:i])
			if i < n {
				i++
			}
			continue
		}
		start := i
		for i < n {
			c := line[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '(' || c == ')' || c == '"' || c == '`' {
				break
			}
			if c == '/' && i+1 < n && line[i+1] == '/' {
				break
			}
			i++
		}
		if i > start {
			toks = append(toks, line[start:i])
		}
	}
	return toks
}

type goListModule struct {
	Path     string        `json:"Path"`
	Version  string        `json:"Version"`
	Main     bool          `json:"Main"`
	Indirect bool          `json:"Indirect"`
	Dir      string        `json:"Dir"`
	GoMod    string        `json:"GoMod"`
	Replace  *goListModule `json:"Replace"`
	Update   *goListModule `json:"Update"`
}

// LoadGraph loads the Go toolchain environment, module list, and transitive dependency graph.
func (p *GoProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: go module root directory is empty")
	}

	envMap, err := p.goEnv(ctx, workDir, "GOROOT", "GOMODCACHE", "GOPROXY", "GOPRIVATE", "GOVERSION")
	if err != nil {
		return nil, fmt.Errorf("deps: go env: %w", err)
	}

	listOut, err := p.runCommandOutput(ctx, workDir, nil, p.goBin(), goListModArgs(false)...)
	if err != nil {
		return nil, fmt.Errorf("deps: go list -m -mod=readonly -json all: %w", err)
	}
	listMods, err := parseGoListModules(bytes.NewReader(listOut))
	if err != nil {
		return nil, fmt.Errorf("deps: parse go list output: %w", err)
	}

	// Best-effort transitive graph edges.
	var graphEdges map[string][]string
	if graphOut, graphErr := p.runCommandOutput(ctx, workDir, nil, p.goBin(), "mod", "graph"); graphErr == nil {
		graphEdges = parseGoModGraph(bytes.NewReader(graphOut))
	}

	nodes := buildGoDependencyNodes(listMods, graphEdges)
	vars := make(map[string]string, len(envMap))
	for _, k := range []string{"GOPROXY", "GOPRIVATE", "GOVERSION", "GOROOT", "GOMODCACHE"} {
		if v := envMap[k]; v != "" {
			vars[k] = v
		}
	}

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = goProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = goProviderDisplayName
	}

	return &DependencyGraph{
		ProviderID: goProviderID,
		Module:     resolvedMod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     "go",
			Version:  strings.TrimPrefix(envMap["GOVERSION"], "go"),
			Home:     envMap["GOROOT"],
			CacheDir: envMap["GOMODCACHE"],
			Vars:     vars,
		},
		Nodes: nodes,
	}, nil
}

func parseGoListModules(r io.Reader) ([]goListModule, error) {
	dec := json.NewDecoder(r)
	var mods []goListModule
	for {
		var m goListModule
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if m.Path != "" {
			mods = append(mods, m)
		}
	}
	return mods, nil
}

func parseGoModGraph(r io.Reader) map[string][]string {
	edgeSets := make(map[string]map[string]struct{})
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		parent := stripModuleVersion(fields[0])
		child := stripModuleVersion(fields[1])
		if parent == "" || child == "" || parent == child {
			continue
		}
		if _, ok := edgeSets[parent]; !ok {
			edgeSets[parent] = make(map[string]struct{})
		}
		edgeSets[parent][child] = struct{}{}
	}
	edges := make(map[string][]string, len(edgeSets))
	for parent, children := range edgeSets {
		list := make([]string, 0, len(children))
		for c := range children {
			list = append(list, c)
		}
		sort.Strings(list)
		edges[parent] = list
	}
	return edges
}

func stripModuleVersion(token string) string {
	if idx := strings.IndexByte(token, '@'); idx >= 0 {
		return token[:idx]
	}
	return token
}

func buildGoDependencyNodes(listMods []goListModule, graphEdges map[string][]string) []*DependencyNode {
	depMods := make(map[string]goListModule, len(listMods))
	for _, m := range listMods {
		if m.Main || m.Path == "" {
			continue
		}
		depMods[m.Path] = m
	}

	makeNode := func(m goListModule) *DependencyNode {
		direct := !m.Indirect
		scope := "indirect"
		if direct {
			scope = "direct"
		}
		replaceStr := ""
		localPath := m.Dir
		if m.Replace != nil {
			scope = "replace"
			if m.Replace.Version != "" {
				replaceStr = m.Replace.Path + "@" + m.Replace.Version
			} else {
				replaceStr = m.Replace.Path
			}
			if m.Replace.Dir != "" {
				localPath = m.Replace.Dir
			}
		}
		return &DependencyNode{
			ID:        m.Path,
			Name:      m.Path,
			Version:   m.Version,
			Replace:   replaceStr,
			Direct:    direct,
			Scope:     scope,
			LocalPath: localPath,
		}
	}

	visited := make(map[string]bool, len(depMods))
	expanded := make(map[string]bool, len(depMods))
	totalNodes := 0

	var buildSubtree func(modPath string, depth int, ancestors map[string]bool) *DependencyNode
	buildSubtree = func(modPath string, depth int, ancestors map[string]bool) *DependencyNode {
		m, ok := depMods[modPath]
		if !ok {
			return nil
		}
		visited[modPath] = true
		totalNodes++
		node := makeNode(m)

		if depth >= goGraphMaxDepth || totalNodes >= goGraphMaxTotalNodes {
			return node
		}
		if totalNodes >= goGraphCompactAtNodes && expanded[modPath] {
			return node
		}

		childrenPaths := graphEdges[modPath]
		if len(childrenPaths) == 0 {
			return node
		}

		ancestors[modPath] = true
		expanded[modPath] = true
		for _, childPath := range childrenPaths {
			if totalNodes >= goGraphMaxTotalNodes {
				break
			}
			if ancestors[childPath] {
				continue
			}
			if _, exists := depMods[childPath]; !exists {
				continue
			}
			if childNode := buildSubtree(childPath, depth+1, ancestors); childNode != nil {
				node.Children = append(node.Children, childNode)
			}
		}
		delete(ancestors, modPath)
		return node
	}

	directPaths := make([]string, 0, len(depMods))
	for modPath, m := range depMods {
		if !m.Indirect {
			directPaths = append(directPaths, modPath)
		}
	}
	sort.Strings(directPaths)

	nodes := make([]*DependencyNode, 0, len(directPaths))
	for _, modPath := range directPaths {
		ancestors := make(map[string]bool)
		if node := buildSubtree(modPath, 0, ancestors); node != nil {
			nodes = append(nodes, node)
		}
	}

	// Include any remaining indirect modules not reached through direct dependency edges.
	orphanPaths := make([]string, 0)
	for modPath := range depMods {
		if !visited[modPath] {
			orphanPaths = append(orphanPaths, modPath)
		}
	}
	sort.Strings(orphanPaths)
	for _, modPath := range orphanPaths {
		ancestors := make(map[string]bool)
		if node := buildSubtree(modPath, 0, ancestors); node != nil {
			nodes = append(nodes, node)
		}
	}

	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Direct != nodes[j].Direct {
			return nodes[i].Direct
		}
		return nodes[i].ID < nodes[j].ID
	})
	return nodes
}

// ExternalLibraries returns the read-only Go SDK standard library root and the cached Go Modules group.
func (p *GoProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: go module root directory is empty")
	}

	envMap, err := p.goEnv(ctx, workDir, "GOROOT", "GOMODCACHE", "GOVERSION")
	if err != nil {
		return nil, fmt.Errorf("deps: go env: %w", err)
	}

	var roots []ExternalLibRoot

	goroot := envMap["GOROOT"]
	ver := strings.TrimPrefix(envMap["GOVERSION"], "go")
	if ver == "" {
		ver = mod.Version
	}
	if goroot != "" {
		label := "Go SDK"
		if ver != "" {
			label = "Go " + ver + " SDK"
		}
		roots = append(roots, ExternalLibRoot{
			ProviderID: goProviderID,
			Group:      "Go SDK",
			Label:      label,
			Kind:       "dir",
			Path:       filepath.Join(goroot, "src"),
			ReadOnly:   true,
		})
	}

	listOut, listErr := p.runCommandOutput(ctx, workDir, nil, p.goBin(), goListModArgs(false)...)
	if listErr != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(roots) > 0 {
			return roots, nil
		}
		return nil, fmt.Errorf("deps: go list -m -mod=readonly -json all: %w", listErr)
	}
	listMods, parseErr := parseGoListModules(bytes.NewReader(listOut))
	if parseErr != nil {
		if len(roots) > 0 {
			return roots, nil
		}
		return nil, fmt.Errorf("deps: parse go list output: %w", parseErr)
	}

	subs := make([]ExternalLibRoot, 0, len(listMods))
	for _, m := range listMods {
		if m.Main || m.Path == "" {
			continue
		}
		dir := m.Dir
		if m.Replace != nil && m.Replace.Dir != "" {
			dir = m.Replace.Dir
		}
		if dir == "" {
			continue
		}
		label := m.Path
		if m.Version != "" {
			label = m.Path + "@" + m.Version
		} else if m.Replace != nil && m.Replace.Version != "" {
			label = m.Path + "@" + m.Replace.Version
		}
		subs = append(subs, ExternalLibRoot{
			ProviderID: goProviderID,
			Group:      "Go Modules",
			Label:      label,
			Kind:       "dir",
			Path:       dir,
			ReadOnly:   true,
		})
	}
	sort.Slice(subs, func(i, j int) bool {
		return subs[i].Label < subs[j].Label
	})

	gomodcache := envMap["GOMODCACHE"]
	if len(subs) > 0 || gomodcache != "" {
		roots = append(roots, ExternalLibRoot{
			ProviderID: goProviderID,
			Group:      "Go Modules",
			Label:      fmt.Sprintf("Go Modules (%d)", len(subs)),
			Kind:       "dir",
			Path:       gomodcache,
			ReadOnly:   true,
			SubItems:   subs,
		})
	}

	return roots, nil
}

// Actions returns the supported Go module lifecycle and audit actions.
func (p *GoProvider) Actions(mod ModuleDescriptor) []BuildAction {
	if isGoWorkOnlyModule(mod) {
		return []BuildAction{
			{
				ID:             "work-sync",
				Label:          "Sync Workspace (go work sync)",
				Group:          "sync",
				Description:    "Synchronize the workspace build list back to the workspace's modules",
				NeedsLSPReload: true,
			},
			{
				ID:             "download",
				Label:          "Download Modules (go mod download)",
				Group:          "sync",
				Description:    "Download Go modules into the local module cache",
				NeedsLSPReload: true,
			},
			{
				ID:             "verify",
				Label:          "Verify Checksums (go mod verify)",
				Group:          "audit",
				Description:    "Verify downloaded Go module checksums against go.sum",
				NeedsLSPReload: false,
			},
			{
				ID:             "vulncheck",
				Label:          "Security Audit (govulncheck)",
				Group:          "audit",
				Description:    "Run govulncheck to detect reachable Go vulnerabilities",
				NeedsLSPReload: false,
			},
		}
	}
	return []BuildAction{
		{
			ID:             "tidy",
			Label:          "Sync / Tidy (go mod tidy)",
			Group:          "sync",
			Description:    "Add missing and remove unused Go module dependencies",
			NeedsLSPReload: true,
		},
		{
			ID:             "download",
			Label:          "Download Modules (go mod download)",
			Group:          "sync",
			Description:    "Download Go modules into the local module cache",
			NeedsLSPReload: true,
		},
		{
			ID:             "verify",
			Label:          "Verify Checksums (go mod verify)",
			Group:          "audit",
			Description:    "Verify downloaded Go module checksums against go.sum",
			NeedsLSPReload: false,
		},
		{
			ID:             "vendor",
			Label:          "Sync Vendor (go mod vendor)",
			Group:          "sync",
			Description:    "Populate the vendor directory with module dependencies",
			NeedsLSPReload: true,
		},
		{
			ID:             "vulncheck",
			Label:          "Security Audit (govulncheck)",
			Group:          "audit",
			Description:    "Run govulncheck to detect reachable Go vulnerabilities",
			NeedsLSPReload: false,
		},
	}
}

// RunAction executes a named Go module action and streams combined stdout/stderr to out.
func (p *GoProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: go module root directory is empty")
	}

	var bin string
	var args []string
	switch actionID {
	case "tidy":
		bin = p.goBin()
		args = []string{"mod", "tidy"}
	case "work-sync", "work_sync":
		bin = p.goBin()
		args = []string{"work", "sync"}
	case "download":
		bin = p.goBin()
		args = []string{"mod", "download"}
	case "verify":
		bin = p.goBin()
		args = []string{"mod", "verify"}
	case "vendor":
		bin = p.goBin()
		args = []string{"mod", "vendor"}
	case "vulncheck":
		resolved, err := p.lookupGovulncheck()
		if err != nil {
			return err
		}
		bin = resolved
		args = []string{"./..."}
	default:
		return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
	}

	if len(opts.ExtraArgs) > 0 {
		args = append(args, opts.ExtraArgs...)
	}

	extraEnv := make(map[string]string, len(opts.Env)+1)
	if opts.Offline {
		extraEnv["GOPROXY"] = "off"
	}
	for k, v := range opts.Env {
		extraEnv[k] = v
	}

	return p.runCommandStream(ctx, workDir, extraEnv, out, bin, args...)
}

// CheckUpdates queries available newer versions for all dependencies using `go list -m -u -mod=readonly -json all`.
func (p *GoProvider) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: go module root directory is empty")
	}

	out, err := p.runCommandOutput(ctx, workDir, nil, p.goBin(), goListModArgs(true)...)
	if err != nil {
		return nil, fmt.Errorf("deps: go list -m -u -mod=readonly -json all: %w", err)
	}
	listMods, err := parseGoListModules(bytes.NewReader(out))
	if err != nil {
		return nil, fmt.Errorf("deps: parse go list update output: %w", err)
	}
	return extractOutdatedDeps(listMods), nil
}

func extractOutdatedDeps(listMods []goListModule) []OutdatedDep {
	var outdated []OutdatedDep
	for _, m := range listMods {
		if m.Main || m.Path == "" || m.Update == nil {
			continue
		}
		if m.Update.Version == "" || m.Update.Version == m.Version {
			continue
		}
		outdated = append(outdated, OutdatedDep{
			ID:      m.Path,
			Current: m.Version,
			Latest:  m.Update.Version,
			Direct:  !m.Indirect,
		})
	}
	sort.Slice(outdated, func(i, j int) bool {
		if outdated[i].Direct != outdated[j].Direct {
			return outdated[i].Direct
		}
		return outdated[i].ID < outdated[j].ID
	})
	return outdated
}

// UpgradeDep upgrades depID to version (or "latest" if version is empty) via `go get` followed by `go mod tidy`.
func (p *GoProvider) UpgradeDep(ctx context.Context, mod ModuleDescriptor, depID, version string, out io.Writer) error {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: go module root directory is empty")
	}

	depID = strings.TrimSpace(depID)
	if err := validateGoDepID(depID); err != nil {
		return err
	}
	version = strings.TrimSpace(version)
	if version == "" {
		version = "latest"
	} else if err := validateGoDepVersion(version); err != nil {
		return err
	}

	target := depID + "@" + version
	if err := p.runCommandStream(ctx, workDir, nil, out, p.goBin(), "get", target); err != nil {
		return fmt.Errorf("deps: go get %s: %w", target, err)
	}
	if err := p.runCommandStream(ctx, workDir, nil, out, p.goBin(), "mod", "tidy"); err != nil {
		return fmt.Errorf("deps: go mod tidy after upgrading %s: %w", depID, err)
	}
	return nil
}

func validateGoDepID(depID string) error {
	if depID == "" {
		return errors.New("deps: dependency ID must not be empty")
	}
	if strings.HasPrefix(depID, "-") {
		return fmt.Errorf("deps: invalid dependency ID %q: must not start with '-'", depID)
	}
	if strings.ContainsAny(depID, " \t\r\n@") {
		return fmt.Errorf("deps: invalid dependency ID %q", depID)
	}
	return nil
}

func validateGoDepVersion(version string) error {
	if strings.HasPrefix(version, "-") {
		return fmt.Errorf("deps: invalid dependency version %q: must not start with '-'", version)
	}
	if strings.ContainsAny(version, " \t\r\n") {
		return fmt.Errorf("deps: invalid dependency version %q", version)
	}
	return nil
}

// CheckVulns runs `govulncheck -json ./...` and parses the resulting vulnerability alerts.
func (p *GoProvider) CheckVulns(ctx context.Context, mod ModuleDescriptor) ([]VulnAlert, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: go module root directory is empty")
	}
	bin, err := p.lookupGovulncheck()
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, bin, "-json", "./...")
	cmd.Dir = workDir
	cmd.Env = p.buildEnv(nil)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if runErr != nil {
		// Older govulncheck versions exit with status 3 when vulnerabilities are found.
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 3 || stdout.Len() == 0 {
			errMsg := strings.TrimSpace(stderr.String())
			if errMsg != "" {
				return nil, fmt.Errorf("deps: govulncheck failed: %w: %s", runErr, errMsg)
			}
			return nil, fmt.Errorf("deps: govulncheck failed: %w", runErr)
		}
	}

	alerts, parseErr := ParseGovulncheckJSON(&stdout)
	if parseErr != nil {
		return nil, fmt.Errorf("deps: parse govulncheck output: %w", parseErr)
	}
	return alerts, nil
}

func (p *GoProvider) lookupGovulncheck() (string, error) {
	bin := p.govulncheckBin()
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("deps: govulncheck not found in PATH; install it with: go install golang.org/x/vuln/cmd/govulncheck@latest (%w)", err)
	}
	return resolved, nil
}

type govulnMessage struct {
	OSV     *govulnOSV     `json:"osv"`
	Finding *govulnFinding `json:"finding"`
}

type govulnOSV struct {
	ID       string           `json:"id"`
	Aliases  []string         `json:"aliases"`
	Summary  string           `json:"summary"`
	Details  string           `json:"details"`
	Affected []govulnAffected `json:"affected"`
}

type govulnAffected struct {
	Package struct {
		Name string `json:"name"`
	} `json:"package"`
	Ranges []struct {
		Events []struct {
			Introduced string `json:"introduced"`
			Fixed      string `json:"fixed"`
		} `json:"events"`
	} `json:"ranges"`
}

type govulnFinding struct {
	OSV          string             `json:"osv"`
	FixedVersion string             `json:"fixed_version"`
	Trace        []govulnTraceFrame `json:"trace"`
}

type govulnTraceFrame struct {
	Module   string          `json:"module"`
	Version  string          `json:"version"`
	Package  string          `json:"package"`
	Receiver string          `json:"receiver"`
	Function string          `json:"function"`
	Position *govulnPosition `json:"position"`
}

type govulnPosition struct {
	Filename string `json:"filename"`
	Offset   int    `json:"offset"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
}

// ParseGovulncheckJSON parses the streaming JSON output produced by `govulncheck -json ./...`
// into deduplicated, sorted VulnAlert records.
func ParseGovulncheckJSON(r io.Reader) ([]VulnAlert, error) {
	dec := json.NewDecoder(r)
	osvByID := make(map[string]*govulnOSV)
	var findings []*govulnFinding

	for {
		var msg govulnMessage
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if msg.OSV != nil && msg.OSV.ID != "" {
			osvByID[msg.OSV.ID] = msg.OSV
		}
		if msg.Finding != nil && msg.Finding.OSV != "" {
			findings = append(findings, msg.Finding)
		}
	}

	if len(findings) == 0 {
		return nil, nil
	}

	type alertKey struct {
		id     string
		module string
	}
	merged := make(map[alertKey]*VulnAlert)
	scores := make(map[alertKey]int)

	for _, f := range findings {
		var modName, foundVer string
		if len(f.Trace) > 0 {
			modName = f.Trace[0].Module
			foundVer = f.Trace[0].Version
		}
		osv := osvByID[f.OSV]
		fixedVer := f.FixedVersion
		if fixedVer == "" && osv != nil {
			fixedVer = fallbackFixedVersion(osv, modName)
		}

		stack, score := formatGovulnTrace(f.Trace)
		key := alertKey{id: f.OSV, module: modName}
		alert, exists := merged[key]
		if !exists {
			summary := ""
			var aliases []string
			if osv != nil {
				summary = strings.TrimSpace(osv.Summary)
				if summary == "" {
					summary = firstLine(osv.Details)
				}
				if len(osv.Aliases) > 0 {
					aliases = append([]string(nil), osv.Aliases...)
				}
			}
			alert = &VulnAlert{
				ID:           f.OSV,
				Aliases:      aliases,
				Summary:      summary,
				Module:       modName,
				FoundVersion: foundVer,
				FixedVersion: fixedVer,
				CallStack:    stack,
			}
			merged[key] = alert
			scores[key] = score
			continue
		}

		if alert.FoundVersion == "" && foundVer != "" {
			alert.FoundVersion = foundVer
		}
		if alert.FixedVersion == "" && fixedVer != "" {
			alert.FixedVersion = fixedVer
		}
		if score > scores[key] {
			alert.CallStack = stack
			scores[key] = score
		}
	}

	alerts := make([]VulnAlert, 0, len(merged))
	for _, a := range merged {
		alerts = append(alerts, *a)
	}
	sort.Slice(alerts, func(i, j int) bool {
		if alerts[i].ID != alerts[j].ID {
			return alerts[i].ID < alerts[j].ID
		}
		return alerts[i].Module < alerts[j].Module
	})
	return alerts, nil
}

func formatGovulnTrace(trace []govulnTraceFrame) ([]string, int) {
	if len(trace) == 0 {
		return nil, 0
	}
	stack := make([]string, 0, len(trace))
	score := 0
	for _, frame := range trace {
		var label string
		switch {
		case frame.Package != "" && frame.Function != "":
			if frame.Receiver != "" {
				label = frame.Package + "." + frame.Receiver + "." + frame.Function
			} else {
				label = frame.Package + "." + frame.Function
			}
			score += 10
		case frame.Function != "":
			label = frame.Function
			score += 8
		case frame.Package != "":
			label = frame.Package
			score += 3
		case frame.Module != "":
			label = frame.Module
			if frame.Version != "" {
				label += "@" + frame.Version
			}
			score += 1
		}
		if label == "" {
			continue
		}
		if frame.Position != nil && frame.Position.Filename != "" {
			if frame.Position.Line > 0 {
				label = fmt.Sprintf("%s (%s:%d)", label, frame.Position.Filename, frame.Position.Line)
			} else {
				label = fmt.Sprintf("%s (%s)", label, frame.Position.Filename)
			}
			score += 2
		}
		stack = append(stack, label)
	}
	return stack, score
}

func fallbackFixedVersion(osv *govulnOSV, modName string) string {
	for _, aff := range osv.Affected {
		if modName != "" && aff.Package.Name != "" && aff.Package.Name != modName {
			continue
		}
		for _, rng := range aff.Ranges {
			for _, ev := range rng.Events {
				if ev.Fixed != "" {
					return ev.Fixed
				}
			}
		}
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

func (p *GoProvider) goEnv(ctx context.Context, workDir string, keys ...string) (map[string]string, error) {
	args := append([]string{"env", "-json"}, keys...)
	out, err := p.runCommandOutput(ctx, workDir, nil, p.goBin(), args...)
	if err != nil {
		return nil, err
	}
	var envMap map[string]string
	if err := json.Unmarshal(out, &envMap); err != nil {
		return nil, fmt.Errorf("decode go env json: %w", err)
	}
	return envMap, nil
}

func (p *GoProvider) runCommandOutput(ctx context.Context, workDir string, extraEnv map[string]string, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.Env = p.buildEnv(extraEnv)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (p *GoProvider) runCommandStream(ctx context.Context, workDir string, extraEnv map[string]string, out io.Writer, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.Env = p.buildEnv(extraEnv)

	w := out
	if w == nil {
		w = io.Discard
	} else {
		w = &syncWriter{w: w}
	}
	cmd.Stdout = w
	cmd.Stderr = w
	return cmd.Run()
}

func (p *GoProvider) buildEnv(extra map[string]string) []string {
	var layers []map[string]string
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); len(overrides) > 0 {
			layers = append(layers, overrides)
		}
	}
	if len(extra) > 0 {
		layers = append(layers, extra)
	}
	return mergeEnv(os.Environ(), layers...)
}

func mergeEnv(base []string, layers ...map[string]string) []string {
	if len(layers) == 0 {
		out := make([]string, len(base))
		copy(out, base)
		return out
	}

	caseInsensitive := runtime.GOOS == "windows"
	normKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}

	order := make([]string, 0, len(base))
	entries := make(map[string]string, len(base))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		nk := normKey(k)
		if _, exists := entries[nk]; !exists {
			order = append(order, nk)
		}
		entries[nk] = kv
	}

	for _, layer := range layers {
		keys := make([]string, 0, len(layer))
		for k := range layer {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k == "" {
				continue
			}
			nk := normKey(k)
			if _, exists := entries[nk]; !exists {
				order = append(order, nk)
			}
			entries[nk] = k + "=" + layer[k]
		}
	}

	out := make([]string, 0, len(order))
	for _, nk := range order {
		out = append(out, entries[nk])
	}
	return out
}

func moduleWorkDir(mod ModuleDescriptor) string {
	if dir := strings.TrimSpace(mod.RootDir); dir != "" {
		return filepath.Clean(dir)
	}
	if manifest := strings.TrimSpace(mod.ManifestPath); manifest != "" {
		return filepath.Dir(filepath.Clean(manifest))
	}
	return ""
}

func isStrictlyWithinDir(baseDir, target string) bool {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
