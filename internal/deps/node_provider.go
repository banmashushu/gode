package deps

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	nodeProviderID          = "node"
	nodeProviderDisplayName = "Node"
)

var _ BuildProvider = (*NodeProvider)(nil)

// NodeProvider implements BuildProvider for Node.js / TypeScript projects using npm, pnpm, yarn, or bun.
type NodeProvider struct {
	// EnvOverrides optionally supplies extra environment variables merged on top of os.Environ().
	EnvOverrides func() map[string]string

	// BinOverrides optionally overrides package manager executables (e.g., {"npm": "/path/to/mock"}).
	BinOverrides map[string]string
}

// NewNodeProvider constructs a NodeProvider with automatic package manager detection.
func NewNodeProvider() *NodeProvider {
	return &NodeProvider{}
}

// ID returns "node".
func (p *NodeProvider) ID() string {
	return nodeProviderID
}

// DisplayName returns "Node".
func (p *NodeProvider) DisplayName() string {
	return nodeProviderDisplayName
}

func (p *NodeProvider) pmBin(pm string) string {
	if p.BinOverrides != nil {
		if b := strings.TrimSpace(p.BinOverrides[pm]); b != "" {
			return b
		}
	}
	return pm
}

// DetectNodePackageManager detects the Node package manager for dir based on lockfiles and workspace files:
// pnpm (pnpm-lock.yaml / pnpm-workspace.yaml), yarn (yarn.lock), bun (bun.lockb / bun.lock), else npm.
func DetectNodePackageManager(dir string) string {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." {
		return "npm"
	}

	// Check dir first, then immediate workspace parent if dir is a child package.
	candidates := []string{cleanDir}
	if parent := filepath.Dir(cleanDir); parent != cleanDir {
		if fileExists(filepath.Join(parent, "pnpm-workspace.yaml")) || fileExists(filepath.Join(parent, "package.json")) {
			candidates = append(candidates, parent)
		}
	}

	for _, d := range candidates {
		if fileExists(filepath.Join(d, "pnpm-lock.yaml")) || fileExists(filepath.Join(d, "pnpm-workspace.yaml")) {
			return "pnpm"
		}
		if fileExists(filepath.Join(d, "yarn.lock")) {
			return "yarn"
		}
		if fileExists(filepath.Join(d, "bun.lockb")) || fileExists(filepath.Join(d, "bun.lock")) {
			return "bun"
		}
		if fileExists(filepath.Join(d, "package-lock.json")) {
			return "npm"
		}
	}

	// Check packageManager field in package.json as a secondary hint.
	if pkg, err := nodeReadPackageJSON(filepath.Join(cleanDir, "package.json")); err == nil {
		pmField := strings.ToLower(strings.TrimSpace(pkg.PackageManager))
		switch {
		case strings.HasPrefix(pmField, "pnpm@") || pmField == "pnpm":
			return "pnpm"
		case strings.HasPrefix(pmField, "yarn@") || pmField == "yarn":
			return "yarn"
		case strings.HasPrefix(pmField, "bun@") || pmField == "bun":
			return "bun"
		case strings.HasPrefix(pmField, "npm@") || pmField == "npm":
			return "npm"
		}
	}

	return "npm"
}

// Detect inspects root using pure-Go parsing of package.json and pnpm-workspace.yaml.
func (p *NodeProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, false
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	pkgJSONPath := filepath.Join(cleanRoot, "package.json")
	pnpmWsPath := filepath.Join(cleanRoot, "pnpm-workspace.yaml")

	if fileExists(pkgJSONPath) || fileExists(pnpmWsPath) {
		mod, parseErr := nodeParseRootDescriptor(cleanRoot, pkgJSONPath, pnpmWsPath)
		if parseErr != nil {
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
		subPkg := filepath.Join(subDir, "package.json")
		subPnpm := filepath.Join(subDir, "pnpm-workspace.yaml")
		if !fileExists(subPkg) && !fileExists(subPnpm) {
			continue
		}
		mod, parseErr := nodeParseRootDescriptor(subDir, subPkg, subPnpm)
		if parseErr != nil {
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

// LoadGraph reads package.json dependencies and devDependencies, resolves installed node_modules
// paths on disk, and populates ToolchainEnv with the detected package manager.
func (p *NodeProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: node module root directory is empty")
	}

	pkgPath := filepath.Join(workDir, "package.json")
	if mod.ManifestPath != "" && strings.EqualFold(filepath.Base(mod.ManifestPath), "package.json") {
		pkgPath = mod.ManifestPath
	}

	var pkg nodePackageJSON
	if fileExists(pkgPath) {
		parsed, err := nodeReadPackageJSON(pkgPath)
		if err != nil {
			return nil, fmt.Errorf("deps: parse package.json: %w", err)
		}
		pkg = parsed
	} else if !fileExists(filepath.Join(workDir, "pnpm-workspace.yaml")) {
		return nil, fmt.Errorf("deps: package.json not found in %s", workDir)
	}

	pm := DetectNodePackageManager(workDir)
	nodeModulesDir := filepath.Join(workDir, "node_modules")
	cacheDir := ""
	if nodeDirExists(nodeModulesDir) {
		cacheDir = nodeModulesDir
	}

	seen := make(map[string]*DependencyNode, len(pkg.Dependencies)+len(pkg.DevDependencies))
	addDeps := func(depsMap map[string]string, scope string) {
		for name, declaredVer := range depsMap {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, exists := seen[name]; exists {
				continue
			}
			localPath := nodeResolveInstalledPkgDir(workDir, name)
			ver := strings.TrimSpace(declaredVer)
			if localPath != "" {
				if installedPkg, err := nodeReadPackageJSON(filepath.Join(localPath, "package.json")); err == nil && strings.TrimSpace(installedPkg.Version) != "" {
					ver = strings.TrimSpace(installedPkg.Version)
				}
			}
			seen[name] = &DependencyNode{
				ID:        name,
				Name:      name,
				Version:   ver,
				Direct:    true,
				Scope:     scope,
				LocalPath: localPath,
			}
		}
	}

	addDeps(pkg.Dependencies, "prod")
	addDeps(pkg.DevDependencies, "dev")

	nodes := make([]*DependencyNode, 0, len(seen))
	for _, n := range seen {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Scope != nodes[j].Scope {
			// "prod" before "dev"
			return nodes[i].Scope == "prod"
		}
		return nodes[i].ID < nodes[j].ID
	})

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = nodeProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = nodeProviderDisplayName
	}
	if resolvedMod.RootDir == "" {
		resolvedMod.RootDir = workDir
	}
	if resolvedMod.ManifestPath == "" && fileExists(pkgPath) {
		resolvedMod.ManifestPath = pkgPath
	}

	return &DependencyGraph{
		ProviderID: nodeProviderID,
		Module:     resolvedMod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     pm,
			CacheDir: cacheDir,
			Vars: map[string]string{
				"packageManager": pm,
			},
		},
		Nodes: nodes,
	}, nil
}

// ExternalLibraries lists installed direct dependencies in node_modules.
func (p *NodeProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		return nil, err
	}
	if graph == nil {
		return nil, nil
	}

	workDir := moduleWorkDir(mod)
	nodeModulesDir := filepath.Join(workDir, "node_modules")

	var subs []ExternalLibRoot
	seen := make(map[string]struct{})
	for _, n := range graph.Nodes {
		if n == nil || strings.TrimSpace(n.LocalPath) == "" {
			continue
		}
		key := canonicalPathKey(n.LocalPath)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		label := n.Name
		if n.Version != "" {
			label = n.Name + "@" + n.Version
		}
		subs = append(subs, ExternalLibRoot{
			ProviderID: nodeProviderID,
			Group:      "Node",
			Label:      label,
			Kind:       "dir",
			Path:       n.LocalPath,
			ReadOnly:   true,
		})
	}

	if len(subs) == 0 {
		return nil, nil
	}

	sort.Slice(subs, func(i, j int) bool {
		return subs[i].Label < subs[j].Label
	})

	return []ExternalLibRoot{
		{
			ProviderID: nodeProviderID,
			Group:      "Node",
			Label:      fmt.Sprintf("node_modules (%d)", len(subs)),
			Kind:       "dir",
			Path:       nodeModulesDir,
			ReadOnly:   true,
			SubItems:   subs,
		},
	}, nil
}

// Actions returns the install sync action plus every script defined in package.json sorted by name.
func (p *NodeProvider) Actions(mod ModuleDescriptor) []BuildAction {
	workDir := moduleWorkDir(mod)
	pm := DetectNodePackageManager(workDir)

	actions := []BuildAction{
		{
			ID:             "install",
			Label:          fmt.Sprintf("Install (%s install)", pm),
			Group:          "sync",
			Description:    fmt.Sprintf("Install project dependencies with %s", pm),
			NeedsLSPReload: true,
		},
	}

	pkgPath := filepath.Join(workDir, "package.json")
	if mod.ManifestPath != "" && strings.EqualFold(filepath.Base(mod.ManifestPath), "package.json") {
		pkgPath = mod.ManifestPath
	}
	pkg, err := nodeReadPackageJSON(pkgPath)
	if err != nil || len(pkg.Scripts) == 0 {
		return actions
	}

	scriptNames := make([]string, 0, len(pkg.Scripts))
	for name := range pkg.Scripts {
		if strings.TrimSpace(name) != "" {
			scriptNames = append(scriptNames, name)
		}
	}
	sort.Strings(scriptNames)

	for _, name := range scriptNames {
		actions = append(actions, BuildAction{
			ID:             "script:" + name,
			Label:          "run " + name,
			Group:          "scripts",
			Description:    strings.TrimSpace(pkg.Scripts[name]),
			NeedsLSPReload: false,
		})
	}
	return actions
}

// RunAction runs `<pm> install` or `<pm> run <script>` and streams combined output to out.
func (p *NodeProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: node module root directory is empty")
	}

	pm := DetectNodePackageManager(workDir)
	bin := p.pmBin(pm)

	var args []string
	switch {
	case actionID == "install":
		args = []string{"install"}
		if opts.Offline {
			args = append(args, "--offline")
		}
		if len(opts.ExtraArgs) > 0 {
			args = append(args, opts.ExtraArgs...)
		}
	case strings.HasPrefix(actionID, "script:"):
		scriptName := strings.TrimSpace(strings.TrimPrefix(actionID, "script:"))
		if scriptName == "" {
			return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
		}
		pkgPath := filepath.Join(workDir, "package.json")
		if mod.ManifestPath != "" && strings.EqualFold(filepath.Base(mod.ManifestPath), "package.json") {
			pkgPath = mod.ManifestPath
		}
		pkg, err := nodeReadPackageJSON(pkgPath)
		if err != nil {
			return fmt.Errorf("deps: read package.json for script %q: %w", scriptName, err)
		}
		if _, ok := pkg.Scripts[scriptName]; !ok {
			return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
		}
		args = []string{"run", scriptName}
		if len(opts.ExtraArgs) > 0 {
			if pm == "npm" {
				args = append(args, "--")
			}
			args = append(args, opts.ExtraArgs...)
		}
	default:
		return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
	}

	return p.runCommandStream(ctx, workDir, opts.Env, out, bin, args...)
}

// CheckUpdates runs `<pm> outdated --json` and parses the JSON output via ParseNpmOutdatedJSON.
func (p *NodeProvider) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: node module root directory is empty")
	}

	pm := DetectNodePackageManager(workDir)
	bin := p.pmBin(pm)

	cmd := exec.CommandContext(ctx, bin, "outdated", "--json")
	cmd.Dir = workDir
	cmd.Env = p.buildEnv(nil)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if runErr != nil {
		// npm, pnpm, and yarn exit with code 1 when outdated dependencies are found.
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || len(bytes.TrimSpace(stdout.Bytes())) == 0 {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return nil, fmt.Errorf("deps: %s outdated --json failed: %w: %s", pm, runErr, msg)
			}
			return nil, fmt.Errorf("deps: %s outdated --json failed: %w", pm, runErr)
		}
	}

	outdated, err := ParseNpmOutdatedJSON(stdout.Bytes())
	if err != nil {
		return nil, err
	}

	// Refine Direct flag using package.json when available.
	pkgPath := filepath.Join(workDir, "package.json")
	if pkg, pkgErr := nodeReadPackageJSON(pkgPath); pkgErr == nil {
		for i := range outdated {
			_, inProd := pkg.Dependencies[outdated[i].ID]
			_, inDev := pkg.DevDependencies[outdated[i].ID]
			if inProd || inDev {
				outdated[i].Direct = true
			}
		}
	}

	return outdated, nil
}

// ParseNpmOutdatedJSON parses JSON output from `npm outdated --json`, `pnpm outdated --json`,
// or `yarn outdated --json` into sorted OutdatedDep entries.
func ParseNpmOutdatedJSON(raw []byte) ([]OutdatedDep, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	type npmOutdatedEntry struct {
		PackageName    string `json:"packageName"`
		Name           string `json:"name"`
		Current        string `json:"current"`
		Wanted         string `json:"wanted"`
		Latest         string `json:"latest"`
		DependencyType string `json:"dependencyType"`
		IsDev          bool   `json:"isDev"`
	}

	merged := make(map[string]OutdatedDep)
	record := func(id, current, latest string) {
		id = strings.TrimSpace(id)
		current = strings.TrimSpace(current)
		latest = strings.TrimSpace(latest)
		if id == "" || latest == "" || latest == current {
			return
		}
		merged[id] = OutdatedDep{
			ID:      id,
			Current: current,
			Latest:  latest,
			Direct:  true,
		}
	}

	// 1. Array form (e.g., pnpm workspace/table JSON array).
	if trimmed[0] == '[' {
		var items []npmOutdatedEntry
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("deps: parse npm outdated array json: %w", err)
		}
		for _, item := range items {
			name := item.PackageName
			if name == "" {
				name = item.Name
			}
			record(name, item.Current, item.Latest)
		}
		return nodeSortedOutdated(merged), nil
	}

	// 2. Check for yarn classic NDJSON stream (multiple JSON objects with "type":"table").
	if nodeLooksLikeYarnOutdatedNDJSON(trimmed) {
		if deps, ok := nodeParseYarnOutdatedNDJSON(trimmed); ok {
			return deps, nil
		}
	}

	// 3. Standard npm/pnpm object map: { "pkg": { "current": "...", "latest": "..." } }
	// Also handles workspace array values: { "pkg": [ { "current": "...", "latest": "..." } ] }.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("deps: parse npm outdated json: %w", err)
	}
	for pkgName, valRaw := range obj {
		v := bytes.TrimSpace(valRaw)
		if len(v) == 0 || bytes.Equal(v, []byte("null")) {
			continue
		}
		if v[0] == '[' {
			var list []npmOutdatedEntry
			if err := json.Unmarshal(v, &list); err != nil {
				return nil, fmt.Errorf("deps: parse npm outdated entry %q: %w", pkgName, err)
			}
			for _, item := range list {
				record(pkgName, item.Current, item.Latest)
			}
			continue
		}
		var item npmOutdatedEntry
		if err := json.Unmarshal(v, &item); err != nil {
			return nil, fmt.Errorf("deps: parse npm outdated entry %q: %w", pkgName, err)
		}
		record(pkgName, item.Current, item.Latest)
	}

	return nodeSortedOutdated(merged), nil
}

func nodeSortedOutdated(m map[string]OutdatedDep) []OutdatedDep {
	if len(m) == 0 {
		return nil
	}
	out := make([]OutdatedDep, 0, len(m))
	for _, d := range m {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

func nodeLooksLikeYarnOutdatedNDJSON(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"type":"table"`)) || bytes.Contains(raw, []byte(`"type": "table"`))
}

func nodeParseYarnOutdatedNDJSON(raw []byte) ([]OutdatedDep, bool) {
	type yarnLine struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	type yarnTableData struct {
		Head []string   `json:"head"`
		Body [][]string `json:"body"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	merged := make(map[string]OutdatedDep)
	foundTable := false
	for {
		var line yarnLine
		if err := dec.Decode(&line); err != nil {
			break
		}
		if line.Type != "table" || len(line.Data) == 0 {
			continue
		}
		var table yarnTableData
		if err := json.Unmarshal(line.Data, &table); err != nil {
			continue
		}
		foundTable = true
		pkgIdx, curIdx, latIdx := -1, -1, -1
		for i, h := range table.Head {
			switch strings.ToLower(strings.TrimSpace(h)) {
			case "package":
				pkgIdx = i
			case "current":
				curIdx = i
			case "latest":
				latIdx = i
			}
		}
		if pkgIdx < 0 || latIdx < 0 {
			continue
		}
		for _, row := range table.Body {
			if pkgIdx >= len(row) || latIdx >= len(row) {
				continue
			}
			id := strings.TrimSpace(row[pkgIdx])
			cur := ""
			if curIdx >= 0 && curIdx < len(row) {
				cur = strings.TrimSpace(row[curIdx])
			}
			lat := strings.TrimSpace(row[latIdx])
			if id == "" || lat == "" || lat == cur {
				continue
			}
			merged[id] = OutdatedDep{
				ID:      id,
				Current: cur,
				Latest:  lat,
				Direct:  true,
			}
		}
	}
	if !foundTable {
		return nil, false
	}
	return nodeSortedOutdated(merged), true
}

// --- package.json & pnpm-workspace.yaml helpers ---

type nodePackageJSON struct {
	Name            string            `json:"name"`
	Version         string            `json:"version"`
	PackageManager  string            `json:"packageManager"`
	Workspaces      json.RawMessage   `json:"workspaces"`
	Scripts         map[string]string `json:"scripts"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
}

func nodeReadPackageJSON(path string) (nodePackageJSON, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nodePackageJSON{}, err
	}
	var pkg nodePackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nodePackageJSON{}, err
	}
	return pkg, nil
}

func nodeExtractWorkspaces(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var list []string
		if err := json.Unmarshal(trimmed, &list); err == nil {
			return list
		}
		return nil
	}
	if trimmed[0] == '{' {
		var obj struct {
			Packages []string `json:"packages"`
		}
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return obj.Packages
		}
	}
	return nil
}

func nodeParsePnpmWorkspaceYAML(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var patterns []string
	inPackages := false
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		rawLine := scanner.Text()
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " \t"))
		if indent == 0 {
			if strings.HasPrefix(trimmed, "packages:") {
				inPackages = true
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "packages:"))
				// Support inline YAML flow sequence: packages: ["packages/*", "apps/*"]
				if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
					inner := strings.TrimSuffix(strings.TrimPrefix(rest, "["), "]")
					for _, item := range strings.Split(inner, ",") {
						v := nodeUnquoteYAMLValue(item)
						if v != "" {
							patterns = append(patterns, v)
						}
					}
					inPackages = false
				}
				continue
			}
			inPackages = false
			continue
		}
		if !inPackages {
			continue
		}
		if strings.HasPrefix(trimmed, "-") {
			item := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			v := nodeUnquoteYAMLValue(item)
			if v != "" {
				patterns = append(patterns, v)
			}
		}
	}
	return patterns, nil
}

func nodeUnquoteYAMLValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if s[0] == '"' {
		if end := strings.IndexByte(s[1:], '"'); end >= 0 {
			return s[1 : 1+end]
		}
		return strings.Trim(s, `"`)
	}
	if s[0] == '\'' {
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end]
		}
		return strings.Trim(s, `'`)
	}
	if hash := strings.IndexByte(s, '#'); hash >= 0 {
		s = strings.TrimSpace(s[:hash])
	}
	return s
}

func nodeParseRootDescriptor(rootDir, pkgJSONPath, pnpmWsPath string) (ModuleDescriptor, error) {
	cleanRoot := filepath.Clean(rootDir)
	var (
		name         = filepath.Base(cleanRoot)
		version      string
		manifestPath string
		wsPatterns   []string
	)

	if fileExists(pkgJSONPath) {
		pkg, err := nodeReadPackageJSON(pkgJSONPath)
		if err != nil {
			return ModuleDescriptor{}, err
		}
		if strings.TrimSpace(pkg.Name) != "" {
			name = strings.TrimSpace(pkg.Name)
		}
		version = strings.TrimSpace(pkg.Version)
		manifestPath = filepath.Clean(pkgJSONPath)
		wsPatterns = append(wsPatterns, nodeExtractWorkspaces(pkg.Workspaces)...)
	}

	if fileExists(pnpmWsPath) {
		if manifestPath == "" {
			manifestPath = filepath.Clean(pnpmWsPath)
		}
		if pnpmPatterns, err := nodeParsePnpmWorkspaceYAML(pnpmWsPath); err == nil {
			wsPatterns = append(wsPatterns, pnpmPatterns...)
		}
	}

	var children []ModuleDescriptor
	if len(wsPatterns) > 0 {
		childDirs := nodeExpandWorkspacePatterns(cleanRoot, wsPatterns)
		for _, cDir := range childDirs {
			cPkgPath := filepath.Join(cDir, "package.json")
			cPkg, err := nodeReadPackageJSON(cPkgPath)
			if err != nil {
				continue
			}
			cName := strings.TrimSpace(cPkg.Name)
			if cName == "" {
				cName = filepath.Base(cDir)
			}
			children = append(children, ModuleDescriptor{
				ProviderID:   nodeProviderID,
				DisplayName:  nodeProviderDisplayName,
				Name:         cName,
				Version:      strings.TrimSpace(cPkg.Version),
				RootDir:      cDir,
				ManifestPath: cPkgPath,
			})
		}
	}

	return ModuleDescriptor{
		ProviderID:   nodeProviderID,
		DisplayName:  nodeProviderDisplayName,
		Name:         name,
		Version:      version,
		RootDir:      cleanRoot,
		ManifestPath: manifestPath,
		Children:     children,
	}, nil
}

func nodeExpandWorkspacePatterns(rootDir string, patterns []string) []string {
	cleanRoot := filepath.Clean(rootDir)
	var includes, excludes []string
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "!") {
			ex := strings.TrimPrefix(pat, "!")
			ex = strings.TrimSuffix(strings.TrimSpace(ex), "/")
			if ex != "" {
				excludes = append(excludes, ex)
			}
			continue
		}
		pat = strings.TrimSuffix(pat, "/")
		includes = append(includes, pat)
	}

	excludedDirs := make(map[string]bool)
	for _, ex := range excludes {
		for _, dir := range nodeMatchWorkspaceGlob(cleanRoot, ex) {
			excludedDirs[canonicalPathKey(dir)] = true
		}
	}

	seen := make(map[string]bool)
	var dirs []string
	rootKey := canonicalPathKey(cleanRoot)

	for _, pat := range includes {
		for _, cand := range nodeMatchWorkspaceGlob(cleanRoot, pat) {
			cleanCand := filepath.Clean(cand)
			key := canonicalPathKey(cleanCand)
			if key == rootKey || excludedDirs[key] || seen[key] {
				continue
			}
			if !fileExists(filepath.Join(cleanCand, "package.json")) {
				continue
			}
			seen[key] = true
			dirs = append(dirs, cleanCand)
		}
	}
	return dirs
}

func nodeMatchWorkspaceGlob(rootDir, pattern string) []string {
	norm := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(pattern)), "./")
	if norm == "" {
		return nil
	}

	// Support recursive "**" patterns (e.g., "packages/**" or "**/sub").
	if strings.Contains(norm, "**") {
		prefix := strings.Split(norm, "**")[0]
		prefix = strings.TrimSuffix(prefix, "/")
		baseDir := rootDir
		if prefix != "" {
			baseDir = filepath.Join(rootDir, filepath.FromSlash(prefix))
		}
		if !nodeDirExists(baseDir) {
			return nil
		}
		var out []string
		_ = filepath.WalkDir(baseDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			if path != baseDir && shouldSkipDetectDir(d.Name()) {
				return filepath.SkipDir
			}
			if fileExists(filepath.Join(path, "package.json")) {
				out = append(out, path)
			}
			return nil
		})
		sort.Strings(out)
		return out
	}

	fullPattern := filepath.Join(rootDir, filepath.FromSlash(norm))
	if strings.ContainsAny(norm, "*?[") {
		matches, err := filepath.Glob(fullPattern)
		if err != nil {
			return nil
		}
		sort.Strings(matches)
		return matches
	}
	return []string{fullPattern}
}

func isSafeNodePkgName(pkgName string) bool {
	for i := 0; i < len(pkgName); i++ {
		if pkgName[i] < 0x20 || pkgName[i] == 0x7f {
			return false
		}
	}
	name := strings.TrimSpace(pkgName)
	if name == "" {
		return false
	}
	if strings.ContainsAny(name, `\`) || filepath.IsAbs(name) || strings.HasPrefix(name, "/") {
		return false
	}
	// Reject Windows drive-letter prefixes (e.g. "C:foo") on any platform.
	if len(name) >= 2 && name[1] == ':' && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
		return false
	}
	parts := strings.Split(name, "/")
	if len(parts) > 2 {
		return false
	}
	if len(parts) == 2 && (len(parts[0]) < 2 || !strings.HasPrefix(parts[0], "@")) {
		return false
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func nodeResolveInstalledPkgDir(workDir, pkgName string) string {
	if !isSafeNodePkgName(pkgName) {
		return ""
	}
	pkgName = strings.TrimSpace(pkgName)
	relPkg := filepath.FromSlash(pkgName)
	checkInNodeModules := func(dir string) string {
		nmDir := filepath.Clean(filepath.Join(dir, "node_modules"))
		cand := filepath.Clean(filepath.Join(nmDir, relPkg))
		if !isStrictlyWithinDir(nmDir, cand) {
			return ""
		}
		if nodeDirExists(cand) {
			return cand
		}
		return ""
	}

	if local := checkInNodeModules(workDir); local != "" {
		return local
	}
	// Support hoisted workspace node_modules up to 2 parent levels if a workspace manifest exists there.
	cur := filepath.Clean(workDir)
	for depth := 0; depth < 2; depth++ {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
		if !fileExists(filepath.Join(cur, "pnpm-workspace.yaml")) && !fileExists(filepath.Join(cur, "package.json")) {
			continue
		}
		if hoisted := checkInNodeModules(cur); hoisted != "" {
			return hoisted
		}
	}
	return ""
}

func nodeDirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func (p *NodeProvider) runCommandStream(ctx context.Context, workDir string, extraEnv map[string]string, out io.Writer, bin string, args ...string) error {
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

func (p *NodeProvider) buildEnv(extra map[string]string) []string {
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
