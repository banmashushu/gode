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
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	cargoProviderID          = "cargo"
	cargoProviderDisplayName = "Cargo"
	cargoGraphMaxDepth       = 8
	cargoGraphMaxTotalNodes  = 4096
	cargoGraphCompactAtNodes = 1024
)

var _ BuildProvider = (*CargoProvider)(nil)

// CargoProvider implements BuildProvider for Rust / Cargo crates and workspaces.
type CargoProvider struct {
	// EnvOverrides optionally supplies extra environment variables merged on top of os.Environ().
	EnvOverrides func() map[string]string

	// CargoBin optionally overrides the "cargo" executable name or path. Defaults to "cargo".
	CargoBin string

	// CargoOutdatedBin optionally overrides the "cargo-outdated" executable name or path.
	// Defaults to "cargo-outdated".
	CargoOutdatedBin string

	// CargoHome optionally overrides CARGO_HOME (defaults to $CARGO_HOME or ~/.cargo).
	CargoHome string
}

// NewCargoProvider constructs a CargoProvider with default toolchain binaries.
func NewCargoProvider() *CargoProvider {
	return &CargoProvider{}
}

// ID returns "cargo".
func (p *CargoProvider) ID() string {
	return cargoProviderID
}

// DisplayName returns "Cargo".
func (p *CargoProvider) DisplayName() string {
	return cargoProviderDisplayName
}

func (p *CargoProvider) cargoBin() string {
	if strings.TrimSpace(p.CargoBin) != "" {
		return p.CargoBin
	}
	return "cargo"
}

func (p *CargoProvider) cargoOutdatedBin() string {
	if strings.TrimSpace(p.CargoOutdatedBin) != "" {
		return p.CargoOutdatedBin
	}
	return "cargo-outdated"
}

func (p *CargoProvider) cargoHomeDir() string {
	if h := strings.TrimSpace(p.CargoHome); h != "" {
		return filepath.Clean(h)
	}
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); overrides != nil {
			if h := strings.TrimSpace(overrides["CARGO_HOME"]); h != "" {
				return filepath.Clean(h)
			}
		}
	}
	if h := strings.TrimSpace(os.Getenv("CARGO_HOME")); h != "" {
		return filepath.Clean(h)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cargo")
	}
	return ""
}

// Detect inspects root using a pure-Go Cargo.toml parser (no external processes) for a root
// Cargo.toml (including [workspace] members with glob patterns) or first-level subdirectories.
func (p *CargoProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, false
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	rootManifest := filepath.Join(cleanRoot, "Cargo.toml")
	if fileExists(rootManifest) {
		mod, parseErr := cargoParseManifestDescriptor(cleanRoot, rootManifest, "")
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
		subManifest := filepath.Join(subDir, "Cargo.toml")
		if !fileExists(subManifest) {
			continue
		}
		mod, parseErr := cargoParseManifestDescriptor(subDir, subManifest, "")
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

// LoadGraph runs `cargo metadata --format-version 1` (falling back to `--offline` if network is
// unavailable, and finally falling back to pure-Go Cargo.toml parsing if cargo is unavailable).
func (p *CargoProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: cargo module root directory is empty")
	}

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = cargoProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = cargoProviderDisplayName
	}
	if resolvedMod.RootDir == "" {
		resolvedMod.RootDir = workDir
	}
	if resolvedMod.ManifestPath == "" {
		resolvedMod.ManifestPath = filepath.Join(workDir, "Cargo.toml")
	}

	cargoHome := p.cargoHomeDir()
	registrySrc := ""
	if cargoHome != "" {
		registrySrc = filepath.Join(cargoHome, "registry", "src")
	}

	// 1. Try `cargo metadata --format-version 1`, falling back to `--offline`.
	metaOut, err := p.runCommandOutput(ctx, workDir, nil, p.cargoBin(), "metadata", "--format-version", "1")
	if err != nil && ctx.Err() == nil {
		if offlineOut, offlineErr := p.runCommandOutput(ctx, workDir, nil, p.cargoBin(), "metadata", "--format-version", "1", "--offline"); offlineErr == nil {
			metaOut = offlineOut
			err = nil
		}
	}

	if err == nil && len(bytes.TrimSpace(metaOut)) > 0 {
		graph, parseErr := ParseCargoMetadataJSON(metaOut, resolvedMod)
		if parseErr == nil {
			if graph.Env.Home == "" {
				graph.Env.Home = cargoHome
			}
			if graph.Env.CacheDir == "" {
				graph.Env.CacheDir = registrySrc
			}
			if verOut, verErr := p.runCommandOutput(ctx, workDir, nil, p.cargoBin(), "--version"); verErr == nil {
				graph.Env.Version = cargoParseVersionString(string(verOut))
			}
			return graph, nil
		}
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 2. Graceful fallback: parse Cargo.toml directly when cargo is missing or failed.
	return p.loadGraphFromManifest(resolvedMod, cargoHome, registrySrc)
}

func (p *CargoProvider) loadGraphFromManifest(mod ModuleDescriptor, cargoHome, registrySrc string) (*DependencyGraph, error) {
	manifestPath := mod.ManifestPath
	if manifestPath == "" {
		manifestPath = filepath.Join(moduleWorkDir(mod), "Cargo.toml")
	}
	parsed, err := cargoParseTOMLFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("deps: read Cargo.toml: %w", err)
	}

	workspaceDepVersions := make(map[string]string, len(parsed.WorkspaceDeps))
	for _, dep := range parsed.WorkspaceDeps {
		if dep.Version != "" {
			workspaceDepVersions[dep.Name] = dep.Version
		}
	}

	type depKey struct {
		name string
	}
	depMap := make(map[depKey]*DependencyNode)
	scopeRank := map[string]int{"direct": 3, "build": 2, "dev": 1}

	addDeps := func(baseDir string, list []cargoManifestDep) {
		for _, dep := range list {
			ver := dep.Version
			if ver == "" && dep.Workspace {
				ver = workspaceDepVersions[dep.Name]
			}
			localPath := ""
			if dep.Path != "" {
				pPath := dep.Path
				if !filepath.IsAbs(pPath) {
					pPath = filepath.Join(baseDir, pPath)
				}
				localPath = filepath.Clean(pPath)
			} else if registrySrc != "" && ver != "" {
				localPath = cargoFindRegistryCrateDir(registrySrc, dep.Name, ver)
			}
			scope := dep.Scope
			if scope == "" {
				scope = "direct"
			}
			key := depKey{name: dep.Name}
			if existing, ok := depMap[key]; ok {
				if scopeRank[scope] > scopeRank[existing.Scope] {
					existing.Scope = scope
				}
				if existing.Version == "" && ver != "" {
					existing.Version = ver
				}
				if existing.LocalPath == "" && localPath != "" {
					existing.LocalPath = localPath
				}
				continue
			}
			depMap[key] = &DependencyNode{
				ID:        dep.Name,
				Name:      dep.Name,
				Version:   ver,
				Direct:    true,
				Scope:     scope,
				LocalPath: localPath,
			}
		}
	}

	rootDir := filepath.Dir(manifestPath)
	addDeps(rootDir, parsed.Dependencies)

	// For virtual workspaces (no [package] dependencies at root), aggregate workspace member deps.
	if len(parsed.Dependencies) == 0 && len(parsed.WorkspaceMembers) > 0 {
		memberDirs := cargoExpandWorkspaceMembers(rootDir, parsed.WorkspaceMembers, parsed.WorkspaceExclude)
		for _, mDir := range memberDirs {
			mManifest := filepath.Join(mDir, "Cargo.toml")
			if mParsed, mErr := cargoParseTOMLFile(mManifest); mErr == nil {
				addDeps(mDir, mParsed.Dependencies)
			}
		}
	}
	if len(depMap) == 0 && len(parsed.WorkspaceDeps) > 0 {
		addDeps(rootDir, parsed.WorkspaceDeps)
	}

	nodes := make([]*DependencyNode, 0, len(depMap))
	for _, n := range depMap {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if scopeRank[nodes[i].Scope] != scopeRank[nodes[j].Scope] {
			return scopeRank[nodes[i].Scope] > scopeRank[nodes[j].Scope]
		}
		return nodes[i].ID < nodes[j].ID
	})

	return &DependencyGraph{
		ProviderID: cargoProviderID,
		Module:     mod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     "cargo",
			Home:     cargoHome,
			CacheDir: registrySrc,
		},
		Nodes: nodes,
	}, nil
}

// ExternalLibraries collects external crate directories from LoadGraph (under the Cargo registry)
// into a grouped ExternalLibRoot.
func (p *CargoProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		return nil, err
	}
	if graph == nil {
		return nil, nil
	}

	workDir := moduleWorkDir(mod)
	cargoHome := graph.Env.Home
	if cargoHome == "" {
		cargoHome = p.cargoHomeDir()
	}

	seenPaths := make(map[string]struct{})
	var subs []ExternalLibRoot

	var walk func(nodes []*DependencyNode)
	walk = func(nodes []*DependencyNode) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if lp := strings.TrimSpace(n.LocalPath); lp != "" {
				cleanLP := filepath.Clean(lp)
				if cargoShouldIncludeExternalCrate(cleanLP, workDir, cargoHome) {
					key := canonicalPathKey(cleanLP)
					if _, dup := seenPaths[key]; !dup {
						seenPaths[key] = struct{}{}
						label := n.Name
						if n.Version != "" {
							label = n.Name + "@" + n.Version
						}
						subs = append(subs, ExternalLibRoot{
							ProviderID: cargoProviderID,
							Group:      "Cargo",
							Label:      label,
							Kind:       "dir",
							Path:       cleanLP,
							ReadOnly:   true,
						})
					}
				}
			}
			if len(n.Children) > 0 {
				walk(n.Children)
			}
		}
	}
	walk(graph.Nodes)

	if len(subs) == 0 {
		return nil, nil
	}

	sort.Slice(subs, func(i, j int) bool {
		return subs[i].Label < subs[j].Label
	})

	cacheDir := graph.Env.CacheDir
	if cacheDir == "" && cargoHome != "" {
		cacheDir = filepath.Join(cargoHome, "registry", "src")
	}

	return []ExternalLibRoot{
		{
			ProviderID: cargoProviderID,
			Group:      "Cargo",
			Label:      fmt.Sprintf("Cargo Crates (%d)", len(subs)),
			Kind:       "dir",
			Path:       cacheDir,
			ReadOnly:   true,
			SubItems:   subs,
		},
	}, nil
}

func cargoShouldIncludeExternalCrate(localPath, workDir, cargoHome string) bool {
	if localPath == "" {
		return false
	}
	if cargoIsRegistryPath(localPath, cargoHome) {
		return true
	}
	if workDir != "" && cargoPathWithinDir(localPath, workDir) {
		return false
	}
	return false
}

func cargoIsRegistryPath(localPath, cargoHome string) bool {
	norm := strings.ToLower(filepath.ToSlash(filepath.Clean(localPath)))
	if strings.Contains(norm, "/registry/src/") || strings.Contains(norm, "/git/checkouts/") {
		return true
	}
	if cargoHome != "" {
		regDir := filepath.Join(cargoHome, "registry", "src")
		if cargoPathWithinDir(localPath, regDir) {
			return true
		}
		gitDir := filepath.Join(cargoHome, "git", "checkouts")
		if cargoPathWithinDir(localPath, gitDir) {
			return true
		}
	}
	return false
}

func cargoPathWithinDir(target, base string) bool {
	if target == "" || base == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

// Actions returns the supported Cargo build and dependency actions.
func (p *CargoProvider) Actions(_ ModuleDescriptor) []BuildAction {
	return []BuildAction{
		{
			ID:             "fetch",
			Label:          "Fetch Dependencies (cargo fetch)",
			Group:          "sync",
			Description:    "Fetch dependencies of a package from the network",
			NeedsLSPReload: true,
		},
		{
			ID:             "check",
			Label:          "Check (cargo check)",
			Group:          "lifecycle",
			Description:    "Analyze the current package and report errors without building binaries",
			NeedsLSPReload: false,
		},
		{
			ID:             "build",
			Label:          "Build (cargo build)",
			Group:          "lifecycle",
			Description:    "Compile the current package",
			NeedsLSPReload: false,
		},
		{
			ID:             "test",
			Label:          "Test (cargo test)",
			Group:          "lifecycle",
			Description:    "Execute all unit and integration tests",
			NeedsLSPReload: false,
		},
		{
			ID:             "clippy",
			Label:          "Clippy (cargo clippy)",
			Group:          "audit",
			Description:    "Run Clippy lints to catch common mistakes and improve Rust code",
			NeedsLSPReload: false,
		},
		{
			ID:             "update",
			Label:          "Update Dependencies (cargo update)",
			Group:          "sync",
			Description:    "Update dependencies listed in Cargo.lock",
			NeedsLSPReload: true,
		},
	}
}

// RunAction executes a named Cargo action and streams combined stdout/stderr to out.
func (p *CargoProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: cargo module root directory is empty")
	}

	var args []string
	switch actionID {
	case "fetch":
		args = []string{"fetch"}
	case "check":
		args = []string{"check"}
	case "build":
		args = []string{"build"}
	case "test":
		args = []string{"test"}
	case "clippy":
		args = []string{"clippy"}
	case "update":
		args = []string{"update"}
	default:
		return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
	}

	if opts.Offline {
		args = append(args, "--offline")
	}
	if len(opts.ExtraArgs) > 0 {
		args = append(args, opts.ExtraArgs...)
	}

	return p.runCommandStream(ctx, workDir, opts.Env, out, p.cargoBin(), args...)
}

// CheckUpdates checks for outdated Cargo crates using `cargo-outdated` when installed,
// or returns ErrNotSupported if `cargo-outdated` is unavailable.
func (p *CargoProvider) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: cargo module root directory is empty")
	}
	if _, err := exec.LookPath(p.cargoOutdatedBin()); err != nil {
		return nil, ErrNotSupported
	}
	out, err := p.runCommandOutput(ctx, workDir, nil, p.cargoBin(), "outdated", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("deps: cargo outdated: %w", err)
	}
	return ParseCargoOutdatedJSON(out)
}

// ParseCargoOutdatedJSON parses the JSON output of `cargo outdated --format json`.
func ParseCargoOutdatedJSON(raw []byte) ([]OutdatedDep, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	type outdatedEntry struct {
		Name    string `json:"name"`
		Project string `json:"project"`
		Compat  string `json:"compat"`
		Latest  string `json:"latest"`
		Kind    string `json:"kind"`
	}
	type outdatedCrate struct {
		CrateName    string          `json:"crate_name"`
		Dependencies []outdatedEntry `json:"dependencies"`
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	seen := make(map[string]OutdatedDep)
	for {
		var c outdatedCrate
		if err := dec.Decode(&c); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("deps: parse cargo outdated json: %w", err)
		}
		for _, dep := range c.Dependencies {
			latest := strings.TrimSpace(dep.Latest)
			if latest == "" || latest == "---" {
				latest = strings.TrimSpace(dep.Compat)
			}
			current := strings.TrimSpace(dep.Project)
			if dep.Name == "" || latest == "" || latest == "---" || latest == current {
				continue
			}
			seen[dep.Name] = OutdatedDep{
				ID:      dep.Name,
				Current: current,
				Latest:  latest,
				Direct:  true,
			}
		}
	}

	out := make([]OutdatedDep, 0, len(seen))
	for _, d := range seen {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

type cargoMetadataPayload struct {
	Packages         []cargoMetadataPackage `json:"packages"`
	WorkspaceMembers []string               `json:"workspace_members"`
	Resolve          *cargoMetadataResolve  `json:"resolve"`
	TargetDirectory  string                 `json:"target_directory"`
	WorkspaceRoot    string                 `json:"workspace_root"`
}

type cargoMetadataPackage struct {
	Name         string                 `json:"name"`
	Version      string                 `json:"version"`
	ID           string                 `json:"id"`
	Source       *string                `json:"source"`
	ManifestPath string                 `json:"manifest_path"`
	Dependencies []cargoMetadataDepSpec `json:"dependencies"`
}

type cargoMetadataDepSpec struct {
	Name   string  `json:"name"`
	Req    string  `json:"req"`
	Kind   *string `json:"kind"`
	Rename *string `json:"rename"`
}

type cargoMetadataResolve struct {
	Nodes []cargoMetadataResolveNode `json:"nodes"`
	Root  *string                    `json:"root"`
}

type cargoMetadataResolveNode struct {
	ID           string                    `json:"id"`
	Dependencies []string                  `json:"dependencies"`
	Deps         []cargoMetadataResolveDep `json:"deps"`
}

type cargoMetadataResolveDep struct {
	Name     string                        `json:"name"`
	Pkg      string                        `json:"pkg"`
	DepKinds []cargoMetadataResolveDepKind `json:"dep_kinds"`
}

type cargoMetadataResolveDepKind struct {
	Kind   *string `json:"kind"`
	Target *string `json:"target"`
}

// ParseCargoMetadataJSON parses the JSON output of `cargo metadata --format-version 1`
// into a resolved DependencyGraph.
func ParseCargoMetadataJSON(raw []byte, mod ModuleDescriptor) (*DependencyGraph, error) {
	var meta cargoMetadataPayload
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("deps: parse cargo metadata json: %w", err)
	}

	pkgByID := make(map[string]cargoMetadataPackage, len(meta.Packages))
	nameCount := make(map[string]int, len(meta.Packages))
	wsSet := make(map[string]bool, len(meta.WorkspaceMembers)+1)
	for _, id := range meta.WorkspaceMembers {
		wsSet[id] = true
	}
	if meta.Resolve != nil && meta.Resolve.Root != nil && *meta.Resolve.Root != "" {
		wsSet[*meta.Resolve.Root] = true
	}

	var detectedCacheDir string
	for _, pkg := range meta.Packages {
		pkgByID[pkg.ID] = pkg
		if !wsSet[pkg.ID] {
			nameCount[pkg.Name]++
		}
		if detectedCacheDir == "" && pkg.ManifestPath != "" {
			if dir := cargoExtractRegistrySrcRoot(filepath.Dir(pkg.ManifestPath)); dir != "" {
				detectedCacheDir = dir
			}
		}
	}

	// Build resolve adjacency and direct workspace dependency scopes.
	directScope := make(map[string]string)
	scopeRank := map[string]int{"direct": 3, "build": 2, "dev": 1, "indirect": 0}
	edges := make(map[string][]string)

	if meta.Resolve != nil {
		for _, rn := range meta.Resolve.Nodes {
			childSet := make(map[string]struct{})
			if len(rn.Deps) > 0 {
				for _, d := range rn.Deps {
					if d.Pkg == "" || d.Pkg == rn.ID {
						continue
					}
					if wsSet[rn.ID] && !wsSet[d.Pkg] {
						sc := cargoScopeFromDepKinds(d.DepKinds)
						if scopeRank[sc] > scopeRank[directScope[d.Pkg]] {
							directScope[d.Pkg] = sc
						}
					}
					if !wsSet[d.Pkg] {
						childSet[d.Pkg] = struct{}{}
					}
				}
			} else {
				for _, depID := range rn.Dependencies {
					if depID == "" || depID == rn.ID {
						continue
					}
					if wsSet[rn.ID] && !wsSet[depID] {
						if _, exists := directScope[depID]; !exists {
							directScope[depID] = "direct"
						}
					}
					if !wsSet[depID] {
						childSet[depID] = struct{}{}
					}
				}
			}
			if len(childSet) > 0 {
				children := make([]string, 0, len(childSet))
				for cid := range childSet {
					children = append(children, cid)
				}
				sort.Slice(children, func(i, j int) bool {
					pi, pj := pkgByID[children[i]], pkgByID[children[j]]
					if pi.Name != pj.Name {
						return pi.Name < pj.Name
					}
					return pi.Version < pj.Version
				})
				edges[rn.ID] = children
			}
		}
	}

	makeNode := func(pkgID string, direct bool, scope string) *DependencyNode {
		pkg := pkgByID[pkgID]
		id := pkg.Name
		if nameCount[pkg.Name] > 1 && pkg.Version != "" {
			id = pkg.Name + "@" + pkg.Version
		}
		localPath := ""
		if pkg.ManifestPath != "" {
			localPath = filepath.Dir(filepath.Clean(pkg.ManifestPath))
		}
		if scope == "" {
			if direct {
				scope = "direct"
			} else {
				scope = "indirect"
			}
		}
		return &DependencyNode{
			ID:        id,
			Name:      pkg.Name,
			Version:   pkg.Version,
			Direct:    direct,
			Scope:     scope,
			LocalPath: localPath,
		}
	}

	visited := make(map[string]bool, len(pkgByID))
	expanded := make(map[string]bool, len(pkgByID))
	totalNodes := 0

	var buildSubtree func(pkgID string, depth int, direct bool, scope string, ancestors map[string]bool) *DependencyNode
	buildSubtree = func(pkgID string, depth int, direct bool, scope string, ancestors map[string]bool) *DependencyNode {
		if _, ok := pkgByID[pkgID]; !ok {
			return nil
		}
		visited[pkgID] = true
		totalNodes++
		node := makeNode(pkgID, direct, scope)

		if depth >= cargoGraphMaxDepth || totalNodes >= cargoGraphMaxTotalNodes {
			return node
		}
		if totalNodes >= cargoGraphCompactAtNodes && expanded[pkgID] {
			return node
		}
		childrenIDs := edges[pkgID]
		if len(childrenIDs) == 0 {
			return node
		}

		ancestors[pkgID] = true
		expanded[pkgID] = true
		for _, cid := range childrenIDs {
			if totalNodes >= cargoGraphMaxTotalNodes {
				break
			}
			if ancestors[cid] || wsSet[cid] {
				continue
			}
			if childNode := buildSubtree(cid, depth+1, false, "indirect", ancestors); childNode != nil {
				node.Children = append(node.Children, childNode)
			}
		}
		delete(ancestors, pkgID)
		return node
	}

	directIDs := make([]string, 0, len(directScope))
	for pkgID := range directScope {
		if _, ok := pkgByID[pkgID]; ok {
			directIDs = append(directIDs, pkgID)
		}
	}
	sort.Slice(directIDs, func(i, j int) bool {
		si, sj := directScope[directIDs[i]], directScope[directIDs[j]]
		if scopeRank[si] != scopeRank[sj] {
			return scopeRank[si] > scopeRank[sj]
		}
		pi, pj := pkgByID[directIDs[i]], pkgByID[directIDs[j]]
		if pi.Name != pj.Name {
			return pi.Name < pj.Name
		}
		return pi.Version < pj.Version
	})

	nodes := make([]*DependencyNode, 0, len(directIDs))
	for _, pkgID := range directIDs {
		ancestors := make(map[string]bool)
		if node := buildSubtree(pkgID, 0, true, directScope[pkgID], ancestors); node != nil {
			nodes = append(nodes, node)
		}
	}

	// Include any external packages not reached from workspace resolve nodes.
	var orphanIDs []string
	for _, pkg := range meta.Packages {
		if wsSet[pkg.ID] || visited[pkg.ID] {
			continue
		}
		orphanIDs = append(orphanIDs, pkg.ID)
	}
	sort.Slice(orphanIDs, func(i, j int) bool {
		pi, pj := pkgByID[orphanIDs[i]], pkgByID[orphanIDs[j]]
		if pi.Name != pj.Name {
			return pi.Name < pj.Name
		}
		return pi.Version < pj.Version
	})
	for _, pkgID := range orphanIDs {
		ancestors := make(map[string]bool)
		if node := buildSubtree(pkgID, 0, false, "indirect", ancestors); node != nil {
			nodes = append(nodes, node)
		}
	}

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = cargoProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = cargoProviderDisplayName
	}

	return &DependencyGraph{
		ProviderID: cargoProviderID,
		Module:     resolvedMod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     "cargo",
			CacheDir: detectedCacheDir,
		},
		Nodes: nodes,
	}, nil
}

func cargoScopeFromDepKinds(kinds []cargoMetadataResolveDepKind) string {
	if len(kinds) == 0 {
		return "direct"
	}
	best := ""
	rank := map[string]int{"direct": 3, "build": 2, "dev": 1}
	for _, dk := range kinds {
		sc := "direct"
		if dk.Kind != nil {
			switch strings.ToLower(strings.TrimSpace(*dk.Kind)) {
			case "dev":
				sc = "dev"
			case "build":
				sc = "build"
			default:
				sc = "direct"
			}
		}
		if rank[sc] > rank[best] {
			best = sc
		}
	}
	if best == "" {
		return "direct"
	}
	return best
}

func cargoExtractRegistrySrcRoot(dir string) string {
	slash := filepath.ToSlash(filepath.Clean(dir))
	lower := strings.ToLower(slash)
	idx := strings.Index(lower, "/registry/src/")
	if idx < 0 {
		return ""
	}
	return filepath.FromSlash(slash[:idx+len("/registry/src")])
}

func cargoFindRegistryCrateDir(registrySrc, name, version string) string {
	cleanVer := strings.TrimLeft(strings.TrimSpace(version), "^~=<> ")
	if cleanVer == "" || strings.ContainsAny(cleanVer, ",* ") {
		return ""
	}
	pattern := filepath.Join(registrySrc, "*", name+"-"+cleanVer)
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	for _, m := range matches {
		if info, statErr := os.Stat(m); statErr == nil && info.IsDir() {
			return m
		}
	}
	return ""
}

func cargoParseVersionString(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) >= 2 && strings.EqualFold(fields[0], "cargo") {
		return fields[1]
	}
	return strings.TrimSpace(raw)
}

// --- Pure-Go Cargo.toml Parser ---

type cargoManifestDep struct {
	Name      string
	Version   string
	Path      string
	Scope     string // "direct" | "dev" | "build"
	Workspace bool
}

type cargoTOMLInfo struct {
	PackageName      string
	PackageVersion   string
	VersionWorkspace bool
	WorkspaceVersion string
	WorkspaceMembers []string
	WorkspaceExclude []string
	Dependencies     []cargoManifestDep
	WorkspaceDeps    []cargoManifestDep
}

func cargoParseManifestDescriptor(rootDir, manifestPath, inheritedWorkspaceVer string) (ModuleDescriptor, error) {
	parsed, err := cargoParseTOMLFile(manifestPath)
	if err != nil {
		return ModuleDescriptor{}, err
	}

	name := parsed.PackageName
	if name == "" {
		name = filepath.Base(rootDir)
	}
	version := parsed.PackageVersion
	if version == "" && parsed.VersionWorkspace {
		if parsed.WorkspaceVersion != "" {
			version = parsed.WorkspaceVersion
		} else {
			version = inheritedWorkspaceVer
		}
	}
	if version == "" && parsed.PackageName == "" {
		version = parsed.WorkspaceVersion
	}

	var children []ModuleDescriptor
	if len(parsed.WorkspaceMembers) > 0 {
		memberDirs := cargoExpandWorkspaceMembers(rootDir, parsed.WorkspaceMembers, parsed.WorkspaceExclude)
		wsVer := parsed.WorkspaceVersion
		if wsVer == "" {
			wsVer = version
		}
		for _, mDir := range memberDirs {
			mManifest := filepath.Join(mDir, "Cargo.toml")
			if !fileExists(mManifest) {
				continue
			}
			child, cErr := cargoParseManifestDescriptor(mDir, mManifest, wsVer)
			if cErr != nil {
				continue
			}
			children = append(children, child)
		}
	}

	return ModuleDescriptor{
		ProviderID:   cargoProviderID,
		DisplayName:  cargoProviderDisplayName,
		Name:         name,
		Version:      version,
		RootDir:      filepath.Clean(rootDir),
		ManifestPath: filepath.Clean(manifestPath),
		Children:     children,
	}, nil
}

func cargoExpandWorkspaceMembers(rootDir string, members, excludes []string) []string {
	cleanRoot := filepath.Clean(rootDir)
	excluded := make(map[string]bool)
	for _, ex := range excludes {
		ex = strings.TrimSpace(ex)
		if ex == "" {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(cleanRoot, filepath.FromSlash(ex)))
		if err == nil && len(matches) > 0 {
			for _, m := range matches {
				excluded[canonicalPathKey(m)] = true
			}
		} else {
			excluded[canonicalPathKey(filepath.Join(cleanRoot, filepath.FromSlash(ex)))] = true
		}
	}

	seen := make(map[string]bool)
	var dirs []string
	for _, pattern := range members {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		fullPattern := filepath.Join(cleanRoot, filepath.FromSlash(pattern))
		var candidates []string
		if strings.ContainsAny(pattern, "*?[") {
			matches, err := filepath.Glob(fullPattern)
			if err == nil {
				sort.Strings(matches)
				candidates = matches
			}
		} else {
			candidates = []string{fullPattern}
		}
		for _, cand := range candidates {
			cleanCand := filepath.Clean(cand)
			if canonicalPathKey(cleanCand) == canonicalPathKey(cleanRoot) {
				continue
			}
			if excluded[canonicalPathKey(cleanCand)] {
				continue
			}
			if seen[canonicalPathKey(cleanCand)] {
				continue
			}
			if !fileExists(filepath.Join(cleanCand, "Cargo.toml")) {
				continue
			}
			seen[canonicalPathKey(cleanCand)] = true
			dirs = append(dirs, cleanCand)
		}
	}
	return dirs
}

func cargoParseTOMLFile(path string) (cargoTOMLInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return cargoTOMLInfo{}, err
	}
	return cargoParseTOML(string(data)), nil
}

func cargoParseTOML(content string) cargoTOMLInfo {
	var info cargoTOMLInfo
	lines := cargoSplitLines(content)

	section := ""
	subDepName := ""
	subDepScope := ""
	subDepWorkspace := false
	var currentSubDep *cargoManifestDep

	flushSubDep := func() {
		if currentSubDep == nil {
			return
		}
		if subDepWorkspace {
			info.WorkspaceDeps = append(info.WorkspaceDeps, *currentSubDep)
		} else {
			info.Dependencies = append(info.Dependencies, *currentSubDep)
		}
		currentSubDep = nil
		subDepName = ""
		subDepScope = ""
		subDepWorkspace = false
	}

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(cargoStripTOMLComment(lines[i]))
		if line == "" {
			continue
		}

		// Section header: [section] or [[array-table]]
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flushSubDep()
			header := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
			if strings.HasPrefix(header, "[") && strings.HasSuffix(header, "]") {
				section = header
				continue
			}
			section = header
			if name, scope, isWs, ok := cargoParseDepSubtable(section); ok {
				subDepName = name
				subDepScope = scope
				subDepWorkspace = isWs
				currentSubDep = &cargoManifestDep{Name: subDepName, Scope: subDepScope}
			}
			continue
		}

		key, val, ok := cargoSplitKeyValue(line)
		if !ok {
			continue
		}

		// Accumulate multi-line arrays [...] or inline tables {...}.
		for cargoHasUnclosedBrackets(val) && i+1 < len(lines) {
			i++
			next := strings.TrimSpace(cargoStripTOMLComment(lines[i]))
			if next != "" {
				val += " " + next
			}
		}

		if currentSubDep != nil {
			switch key {
			case "version":
				currentSubDep.Version = cargoUnquoteTOML(val)
			case "path":
				currentSubDep.Path = cargoUnquoteTOML(val)
			case "workspace":
				if strings.TrimSpace(val) == "true" {
					currentSubDep.Workspace = true
				}
			}
			continue
		}

		switch section {
		case "package":
			switch key {
			case "name":
				if info.PackageName == "" {
					info.PackageName = cargoUnquoteTOML(val)
				}
			case "version":
				if strings.HasPrefix(strings.TrimSpace(val), "{") {
					fields := cargoParseInlineTable(val)
					if fields["workspace"] == "true" {
						info.VersionWorkspace = true
					}
				} else if info.PackageVersion == "" {
					info.PackageVersion = cargoUnquoteTOML(val)
				}
			case "version.workspace":
				if strings.TrimSpace(val) == "true" {
					info.VersionWorkspace = true
				}
			}
		case "workspace":
			switch key {
			case "members":
				info.WorkspaceMembers = append(info.WorkspaceMembers, cargoParseStringArray(val)...)
			case "exclude":
				info.WorkspaceExclude = append(info.WorkspaceExclude, cargoParseStringArray(val)...)
			}
		case "workspace.package":
			if key == "version" && info.WorkspaceVersion == "" {
				info.WorkspaceVersion = cargoUnquoteTOML(val)
			}
		case "workspace.dependencies":
			dep := cargoParseDepEntry(key, val, "direct")
			if dep.Name != "" {
				info.WorkspaceDeps = append(info.WorkspaceDeps, dep)
			}
		default:
			if scope, isDepSection := cargoDepSectionScope(section); isDepSection {
				dep := cargoParseDepEntry(key, val, scope)
				if dep.Name != "" {
					info.Dependencies = append(info.Dependencies, dep)
				}
			}
		}
	}
	flushSubDep()
	return info
}

func cargoDepSectionScope(section string) (string, bool) {
	switch section {
	case "dependencies":
		return "direct", true
	case "dev-dependencies":
		return "dev", true
	case "build-dependencies":
		return "build", true
	}
	if strings.HasPrefix(section, "target.") {
		switch {
		case strings.HasSuffix(section, ".dependencies"):
			return "direct", true
		case strings.HasSuffix(section, ".dev-dependencies"):
			return "dev", true
		case strings.HasSuffix(section, ".build-dependencies"):
			return "build", true
		}
	}
	return "", false
}

func cargoParseDepSubtable(section string) (name, scope string, isWorkspace, ok bool) {
	prefixes := []struct {
		prefix string
		scope  string
		isWs   bool
	}{
		{"workspace.dependencies.", "direct", true},
		{"dependencies.", "direct", false},
		{"dev-dependencies.", "dev", false},
		{"build-dependencies.", "build", false},
	}
	for _, p := range prefixes {
		if strings.HasPrefix(section, p.prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(section, p.prefix))
			rest = cargoUnquoteTOML(rest)
			if rest != "" && !strings.Contains(rest, ".") {
				return rest, p.scope, p.isWs, true
			}
		}
	}
	return "", "", false, false
}

func cargoParseDepEntry(rawKey, rawVal, scope string) cargoManifestDep {
	name := cargoUnquoteTOML(rawKey)
	if dot := strings.IndexByte(name, '.'); dot >= 0 && !strings.HasPrefix(rawKey, `"`) && !strings.HasPrefix(rawKey, `'`) {
		// Dotted key like `serde.workspace = true` or `serde.version = "1.0"`.
		base := strings.TrimSpace(name[:dot])
		field := strings.TrimSpace(name[dot+1:])
		dep := cargoManifestDep{Name: base, Scope: scope}
		switch field {
		case "version":
			dep.Version = cargoUnquoteTOML(rawVal)
		case "path":
			dep.Path = cargoUnquoteTOML(rawVal)
		case "workspace":
			dep.Workspace = strings.TrimSpace(rawVal) == "true"
		}
		return dep
	}

	dep := cargoManifestDep{Name: name, Scope: scope}
	val := strings.TrimSpace(rawVal)
	if strings.HasPrefix(val, "{") {
		fields := cargoParseInlineTable(val)
		dep.Version = fields["version"]
		dep.Path = fields["path"]
		if fields["workspace"] == "true" {
			dep.Workspace = true
		}
		if pkg := fields["package"]; pkg != "" {
			dep.Name = pkg
		}
	} else {
		dep.Version = cargoUnquoteTOML(val)
	}
	return dep
}

func cargoSplitLines(s string) []string {
	var lines []string
	scanner := bufio.NewScanner(strings.NewReader(s))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines
}

func cargoStripTOMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func cargoSplitKeyValue(line string) (key, val string, ok bool) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '=':
			k := strings.TrimSpace(line[:i])
			v := strings.TrimSpace(line[i+1:])
			if k == "" {
				return "", "", false
			}
			return k, v, true
		}
	}
	return "", "", false
}

func cargoHasUnclosedBrackets(s string) bool {
	inSingle := false
	inDouble := false
	escaped := false
	square := 0
	curly := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[':
			square++
		case ']':
			square--
		case '{':
			curly++
		case '}':
			curly--
		}
	}
	return square > 0 || curly > 0
}

func cargoParseStringArray(raw string) []string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") {
		return nil
	}
	s = strings.TrimPrefix(s, "[")
	if end := strings.LastIndexByte(s, ']'); end >= 0 {
		s = s[:end]
	}
	parts := cargoSplitTopLevelCommas(s)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		v := cargoUnquoteTOML(part)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func cargoParseInlineTable(raw string) map[string]string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "{") {
		return nil
	}
	s = strings.TrimPrefix(s, "{")
	if end := strings.LastIndexByte(s, '}'); end >= 0 {
		s = s[:end]
	}
	fields := make(map[string]string)
	for _, part := range cargoSplitTopLevelCommas(s) {
		k, v, ok := cargoSplitKeyValue(part)
		if !ok {
			continue
		}
		fields[cargoUnquoteTOML(k)] = cargoUnquoteTOML(v)
	}
	return fields
}

func cargoSplitTopLevelCommas(s string) []string {
	var parts []string
	inSingle := false
	inDouble := false
	escaped := false
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[', '{':
			depth++
		case ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if p := strings.TrimSpace(s[start:i]); p != "" {
					parts = append(parts, p)
				}
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}

func cargoUnquoteTOML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			return unq
		}
		return s[1 : len(s)-1]
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1]
	}
	return s
}

func (p *CargoProvider) runCommandOutput(ctx context.Context, workDir string, extraEnv map[string]string, bin string, args ...string) ([]byte, error) {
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

func (p *CargoProvider) runCommandStream(ctx context.Context, workDir string, extraEnv map[string]string, out io.Writer, bin string, args ...string) error {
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

func (p *CargoProvider) buildEnv(extra map[string]string) []string {
	var layers []map[string]string
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); len(overrides) > 0 {
			layers = append(layers, overrides)
		}
	}
	if p.CargoHome != "" {
		layers = append(layers, map[string]string{"CARGO_HOME": p.CargoHome})
	}
	if len(extra) > 0 {
		layers = append(layers, extra)
	}
	return mergeEnv(os.Environ(), layers...)
}
