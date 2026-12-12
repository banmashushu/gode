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
	"time"
)

const (
	pythonProviderID          = "python"
	pythonProviderDisplayName = "Python"
)

var _ BuildProvider = (*PythonProvider)(nil)

// PythonProvider implements BuildProvider for Python projects using uv, pip, pyproject.toml,
// or requirements.txt.
type PythonProvider struct {
	// EnvOverrides optionally supplies extra environment variables merged on top of os.Environ().
	EnvOverrides func() map[string]string

	// UVBin optionally overrides the "uv" executable name or path. Defaults to "uv".
	UVBin string

	// PipBin optionally overrides the fallback "pip" executable name or path when no venv pip exists.
	PipBin string

	// PytestBin optionally overrides the fallback "pytest" executable name or path when no venv pytest exists.
	PytestBin string
}

// NewPythonProvider constructs a PythonProvider with default toolchain discovery.
func NewPythonProvider() *PythonProvider {
	return &PythonProvider{}
}

// ID returns "python".
func (p *PythonProvider) ID() string {
	return pythonProviderID
}

// DisplayName returns "Python".
func (p *PythonProvider) DisplayName() string {
	return pythonProviderDisplayName
}

func (p *PythonProvider) uvBin() string {
	if strings.TrimSpace(p.UVBin) != "" {
		return p.UVBin
	}
	return "uv"
}

func (p *PythonProvider) hasUV() bool {
	_, err := exec.LookPath(p.uvBin())
	return err == nil
}

func (p *PythonProvider) shouldUseUV(workDir string) bool {
	if workDir == "" {
		return false
	}
	if fileExists(filepath.Join(workDir, "uv.lock")) {
		return true
	}
	if fileExists(filepath.Join(workDir, "pyproject.toml")) && p.hasUV() {
		return true
	}
	return false
}

// DiscoverPythonVenv searches root for a virtual environment (.venv, venv, env) and locates its
// site-packages directory across both Unix (lib/python*/site-packages) and Windows (Lib/site-packages) layouts.
func DiscoverPythonVenv(root string) (venvDir, sitePackages string) {
	cleanRoot := filepath.Clean(strings.TrimSpace(root))
	if cleanRoot == "" || cleanRoot == "." {
		return "", ""
	}

	var fallbackVenv string
	for _, name := range []string{".venv", "venv", "env"} {
		cand := filepath.Join(cleanRoot, name)
		if !pythonDirExists(cand) {
			continue
		}
		if sp := pythonFindSitePackages(cand); sp != "" {
			return cand, sp
		}
		if fallbackVenv == "" && pythonLooksLikeVenv(cand) {
			fallbackVenv = cand
		}
	}
	return fallbackVenv, ""
}

func pythonLooksLikeVenv(dir string) bool {
	if fileExists(filepath.Join(dir, "pyvenv.cfg")) {
		return true
	}
	if fileExists(filepath.Join(dir, "bin", "python")) || fileExists(filepath.Join(dir, "bin", "python3")) {
		return true
	}
	if fileExists(filepath.Join(dir, "Scripts", "python.exe")) || fileExists(filepath.Join(dir, "Scripts", "python")) {
		return true
	}
	return false
}

func pythonFindSitePackages(venvDir string) string {
	// 1. Unix layout: <venv>/lib/python*/site-packages and <venv>/lib64/python*/site-packages
	var unixMatches []string
	for _, libDir := range []string{"lib", "lib64"} {
		pattern := filepath.Join(venvDir, libDir, "python*", "site-packages")
		if matches, err := filepath.Glob(pattern); err == nil {
			for _, m := range matches {
				if pythonDirExists(m) {
					unixMatches = append(unixMatches, filepath.Clean(m))
				}
			}
		}
	}
	if len(unixMatches) > 0 {
		sort.Slice(unixMatches, func(i, j int) bool {
			return pythonCompareSitePackagesPath(unixMatches[i], unixMatches[j])
		})
		return unixMatches[0]
	}

	// 2. Windows layout: <venv>/Lib/site-packages
	winSP := filepath.Join(venvDir, "Lib", "site-packages")
	if pythonDirExists(winSP) {
		return filepath.Clean(winSP)
	}
	return ""
}

func pythonCompareSitePackagesPath(a, b string) bool {
	vaMaj, vaMin := pythonExtractDirVersion(a)
	vbMaj, vbMin := pythonExtractDirVersion(b)
	if vaMaj != vbMaj {
		return vaMaj > vbMaj
	}
	if vaMin != vbMin {
		return vaMin > vbMin
	}
	return a > b
}

func pythonExtractDirVersion(sitePackages string) (int, int) {
	parent := filepath.Base(filepath.Dir(sitePackages))
	if !strings.HasPrefix(strings.ToLower(parent), "python") {
		return 0, 0
	}
	verStr := strings.TrimPrefix(strings.ToLower(parent), "python")
	majStr, minStr, ok := strings.Cut(verStr, ".")
	if !ok {
		maj, _ := strconv.Atoi(verStr)
		return maj, 0
	}
	maj, _ := strconv.Atoi(majStr)
	min, _ := strconv.Atoi(minStr)
	return maj, min
}

func pythonFindVenvExecutable(venvDir, tool string) string {
	if venvDir == "" || tool == "" {
		return ""
	}
	var candidates []string
	if runtime.GOOS == "windows" {
		candidates = []string{
			filepath.Join(venvDir, "Scripts", tool+".exe"),
			filepath.Join(venvDir, "Scripts", tool),
			filepath.Join(venvDir, "bin", tool),
		}
	} else {
		candidates = []string{
			filepath.Join(venvDir, "bin", tool),
			filepath.Join(venvDir, "Scripts", tool+".exe"),
			filepath.Join(venvDir, "Scripts", tool),
		}
	}
	for _, cand := range candidates {
		if fileExists(cand) {
			return cand
		}
	}
	return ""
}

// Detect inspects root using pure-Go parsing for pyproject.toml, uv.lock, or requirements.txt
// (or immediate first-level subdirectories when none exist at root).
func (p *PythonProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, false
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	if mod, ok := pythonDetectDir(cleanRoot); ok {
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
		if mod, ok := pythonDetectDir(subDir); ok {
			mods = append(mods, mod)
		}
	}
	if len(mods) == 0 {
		return nil, false
	}
	sort.Slice(mods, func(i, j int) bool {
		return mods[i].RootDir < mods[j].RootDir
	})
	return mods, true
}

func pythonDetectDir(dir string) (ModuleDescriptor, bool) {
	pyprojectPath := filepath.Join(dir, "pyproject.toml")
	uvLockPath := filepath.Join(dir, "uv.lock")
	reqPath := filepath.Join(dir, "requirements.txt")

	hasPyproject := fileExists(pyprojectPath)
	hasUVLock := fileExists(uvLockPath)
	hasReq := fileExists(reqPath)
	if !hasPyproject && !hasUVLock && !hasReq {
		return ModuleDescriptor{}, false
	}

	name := filepath.Base(dir)
	var version string
	var manifestPath string
	var children []ModuleDescriptor

	if hasPyproject {
		manifestPath = pyprojectPath
		if parsed, err := pythonParsePyprojectFile(pyprojectPath); err == nil {
			if parsed.Name != "" {
				name = parsed.Name
			}
			version = parsed.Version
			if len(parsed.WorkspaceMembers) > 0 {
				children = pythonExpandWorkspaceMembers(dir, parsed.WorkspaceMembers)
			}
		}
	} else if hasReq {
		manifestPath = reqPath
	} else {
		manifestPath = uvLockPath
	}

	return ModuleDescriptor{
		ProviderID:   pythonProviderID,
		DisplayName:  pythonProviderDisplayName,
		Name:         name,
		Version:      version,
		RootDir:      filepath.Clean(dir),
		ManifestPath: filepath.Clean(manifestPath),
		Children:     children,
	}, true
}

func pythonExpandWorkspaceMembers(rootDir string, patterns []string) []ModuleDescriptor {
	cleanRoot := filepath.Clean(rootDir)
	rootKey := canonicalPathKey(cleanRoot)
	seen := make(map[string]bool)
	var children []ModuleDescriptor

	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		fullPattern := filepath.Join(cleanRoot, filepath.FromSlash(pat))
		var candidates []string
		if strings.ContainsAny(pat, "*?[") {
			if matches, err := filepath.Glob(fullPattern); err == nil {
				sort.Strings(matches)
				candidates = matches
			}
		} else {
			candidates = []string{fullPattern}
		}
		for _, cand := range candidates {
			cleanCand := filepath.Clean(cand)
			key := canonicalPathKey(cleanCand)
			if key == rootKey || seen[key] || !fileExists(filepath.Join(cleanCand, "pyproject.toml")) {
				continue
			}
			seen[key] = true
			if child, ok := pythonDetectDir(cleanCand); ok {
				children = append(children, child)
			}
		}
	}
	return children
}

// LoadGraph parses direct requirements from pyproject.toml and/or requirements.txt,
// enriches resolved versions via `<venv>/bin/pip list --format=json` when a virtualenv is found,
// and populates ToolchainEnv with tool ("uv"|"pip"), venv home, and site-packages directory.
func (p *PythonProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: python module root directory is empty")
	}

	venvDir, sitePackages := DiscoverPythonVenv(workDir)
	tool := "pip"
	if p.shouldUseUV(workDir) {
		tool = "uv"
	}

	// 1. Parse declared direct dependencies from pyproject.toml and/or requirements.txt.
	var declared []pythonRequirement
	pyprojectPath := filepath.Join(workDir, "pyproject.toml")
	if fileExists(pyprojectPath) {
		if parsed, err := pythonParsePyprojectFile(pyprojectPath); err == nil {
			declared = append(declared, parsed.Dependencies...)
		}
	}
	reqPath := filepath.Join(workDir, "requirements.txt")
	if fileExists(reqPath) {
		if data, err := os.ReadFile(reqPath); err == nil {
			declared = append(declared, ParsePythonRequirements(string(data))...)
		}
	}

	// 2. Best-effort enrich installed package versions via venv pip list --format=json.
	var installed []PipInstalledPkg
	if pipBin := pythonFindVenvExecutable(venvDir, "pip"); pipBin != "" {
		if out, err := p.runCommandOutput(ctx, workDir, nil, pipBin, "list", "--format=json"); err == nil {
			if parsed, parseErr := ParsePipListJSON(out); parseErr == nil {
				installed = parsed
			}
		}
	}

	installedByNorm := make(map[string]PipInstalledPkg, len(installed))
	for _, pkg := range installed {
		norm := pythonNormalizePkgName(pkg.Name)
		if norm != "" {
			installedByNorm[norm] = pkg
		}
	}

	nodesByNorm := make(map[string]*DependencyNode)
	scopeRank := map[string]int{"direct": 3, "dev": 2, "indirect": 1}

	for _, req := range declared {
		norm := pythonNormalizePkgName(req.Name)
		if norm == "" {
			continue
		}
		scope := req.Scope
		if scope == "" {
			scope = "direct"
		}
		ver := req.Version
		displayName := req.Name
		if inst, ok := installedByNorm[norm]; ok {
			if inst.Version != "" {
				ver = inst.Version
			}
			if inst.Name != "" {
				displayName = inst.Name
			}
		}
		localPath := pythonFindPackageInSitePackages(sitePackages, displayName)
		if existing, dup := nodesByNorm[norm]; dup {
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
		nodesByNorm[norm] = &DependencyNode{
			ID:        displayName,
			Name:      displayName,
			Version:   ver,
			Direct:    true,
			Scope:     scope,
			LocalPath: localPath,
		}
	}

	// Add remaining installed virtualenv packages as indirect dependencies.
	for _, pkg := range installed {
		norm := pythonNormalizePkgName(pkg.Name)
		if norm == "" {
			continue
		}
		if _, exists := nodesByNorm[norm]; exists {
			continue
		}
		nodesByNorm[norm] = &DependencyNode{
			ID:        pkg.Name,
			Name:      pkg.Name,
			Version:   pkg.Version,
			Direct:    false,
			Scope:     "indirect",
			LocalPath: pythonFindPackageInSitePackages(sitePackages, pkg.Name),
		}
	}

	nodes := make([]*DependencyNode, 0, len(nodesByNorm))
	for _, n := range nodesByNorm {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Direct != nodes[j].Direct {
			return nodes[i].Direct
		}
		if scopeRank[nodes[i].Scope] != scopeRank[nodes[j].Scope] {
			return scopeRank[nodes[i].Scope] > scopeRank[nodes[j].Scope]
		}
		return strings.ToLower(nodes[i].ID) < strings.ToLower(nodes[j].ID)
	})

	pyVer := ""
	if maj, min := pythonExtractDirVersion(sitePackages); maj > 0 {
		pyVer = fmt.Sprintf("%d.%d", maj, min)
	}

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = pythonProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = pythonProviderDisplayName
	}
	if resolvedMod.RootDir == "" {
		resolvedMod.RootDir = workDir
	}

	return &DependencyGraph{
		ProviderID: pythonProviderID,
		Module:     resolvedMod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     tool,
			Version:  pyVer,
			Home:     venvDir,
			CacheDir: sitePackages,
		},
		Nodes: nodes,
	}, nil
}

// ExternalLibraries mounts the discovered virtualenv site-packages directory as a read-only root.
func (p *PythonProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: python module root directory is empty")
	}

	_, sitePackages := DiscoverPythonVenv(workDir)
	if sitePackages == "" {
		return nil, nil
	}

	return []ExternalLibRoot{
		{
			ProviderID: pythonProviderID,
			Group:      "Python",
			Label:      "Python site-packages",
			Kind:       "dir",
			Path:       sitePackages,
			ReadOnly:   true,
		},
	}, nil
}

// Actions returns the Python dependency sync and test actions.
func (p *PythonProvider) Actions(mod ModuleDescriptor) []BuildAction {
	workDir := moduleWorkDir(mod)

	syncLabel := "Sync (pip install -e .)"
	syncDesc := "Install editable Python package dependencies via pip"
	if p.shouldUseUV(workDir) {
		syncLabel = "Sync (uv sync)"
		syncDesc = "Synchronize the Python environment using uv"
	} else if fileExists(filepath.Join(workDir, "requirements.txt")) {
		syncLabel = "Sync (pip install -r requirements.txt)"
		syncDesc = "Install dependencies listed in requirements.txt via pip"
	}

	return []BuildAction{
		{
			ID:             "sync",
			Label:          syncLabel,
			Group:          "sync",
			Description:    syncDesc,
			NeedsLSPReload: true,
		},
		{
			ID:             "pytest",
			Label:          "Test (pytest)",
			Group:          "lifecycle",
			Description:    "Run tests with pytest",
			NeedsLSPReload: false,
		},
	}
}

// RunAction executes `sync` (uv sync or pip install) or `pytest`, streaming output to out.
func (p *PythonProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: python module root directory is empty")
	}

	venvDir, _ := DiscoverPythonVenv(workDir)

	var bin string
	var args []string
	switch actionID {
	case "sync":
		if p.shouldUseUV(workDir) {
			bin = p.uvBin()
			args = []string{"sync"}
			if opts.Offline {
				args = append(args, "--offline")
			}
		} else {
			bin = pythonFindVenvExecutable(venvDir, "pip")
			if bin == "" {
				if strings.TrimSpace(p.PipBin) != "" {
					bin = p.PipBin
				} else {
					bin = "pip"
				}
			}
			if fileExists(filepath.Join(workDir, "requirements.txt")) {
				args = []string{"install", "-r", "requirements.txt"}
			} else {
				args = []string{"install", "-e", "."}
			}
			if opts.Offline {
				args = append(args, "--no-index")
			}
		}
	case "pytest":
		bin = pythonFindVenvExecutable(venvDir, "pytest")
		if bin == "" {
			if strings.TrimSpace(p.PytestBin) != "" {
				bin = p.PytestBin
			} else {
				bin = "pytest"
			}
		}
	default:
		return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
	}

	if len(opts.ExtraArgs) > 0 {
		args = append(args, opts.ExtraArgs...)
	}

	return p.runCommandStream(ctx, workDir, opts.Env, out, bin, args...)
}

// CheckUpdates queries outdated packages via `<venv>/bin/pip list --outdated --format=json`
// when a virtualenv pip is available, otherwise returns ErrNotSupported.
func (p *PythonProvider) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: python module root directory is empty")
	}

	venvDir, _ := DiscoverPythonVenv(workDir)
	pipBin := pythonFindVenvExecutable(venvDir, "pip")
	if pipBin == "" {
		return nil, ErrNotSupported
	}

	out, err := p.runCommandOutput(ctx, workDir, nil, pipBin, "list", "--outdated", "--format=json")
	if err != nil {
		return nil, fmt.Errorf("deps: pip list --outdated: %w", err)
	}
	return ParsePipOutdatedJSON(out)
}

// PipInstalledPkg represents a single package record from `pip list --format=json`.
type PipInstalledPkg struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ParsePipListJSON parses JSON output from `pip list --format=json`.
func ParsePipListJSON(raw []byte) ([]PipInstalledPkg, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var pkgs []PipInstalledPkg
	if err := json.Unmarshal(trimmed, &pkgs); err != nil {
		return nil, fmt.Errorf("deps: parse pip list json: %w", err)
	}
	return pkgs, nil
}

// ParsePipOutdatedJSON parses JSON output from `pip list --outdated --format=json`.
func ParsePipOutdatedJSON(raw []byte) ([]OutdatedDep, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	type pipOutdatedEntry struct {
		Name          string `json:"name"`
		Version       string `json:"version"`
		LatestVersion string `json:"latest_version"`
	}
	var entries []pipOutdatedEntry
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, fmt.Errorf("deps: parse pip outdated json: %w", err)
	}
	var out []OutdatedDep
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		cur := strings.TrimSpace(e.Version)
		lat := strings.TrimSpace(e.LatestVersion)
		if name == "" || lat == "" || lat == cur {
			continue
		}
		out = append(out, OutdatedDep{
			ID:      name,
			Current: cur,
			Latest:  lat,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
	})
	return out, nil
}

// --- Pure-Go pyproject.toml & requirements.txt Parsers ---

type pythonRequirement struct {
	Name    string
	Version string
	Scope   string // "direct" | "dev"
}

type pythonPyprojectInfo struct {
	Name             string
	Version          string
	Dependencies     []pythonRequirement
	WorkspaceMembers []string
}

func pythonParsePyprojectFile(path string) (pythonPyprojectInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return pythonPyprojectInfo{}, err
	}
	return pythonParsePyproject(string(data)), nil
}

func pythonParsePyproject(content string) pythonPyprojectInfo {
	var info pythonPyprojectInfo
	lines := pythonSplitLines(content)
	section := ""

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(pythonStripTOMLComment(lines[i]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			header := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
			section = header
			continue
		}

		key, val, ok := pythonSplitKeyValue(line)
		if !ok {
			continue
		}
		for pythonHasUnclosedBrackets(val) && i+1 < len(lines) {
			i++
			next := strings.TrimSpace(pythonStripTOMLComment(lines[i]))
			if next != "" {
				val += " " + next
			}
		}

		switch section {
		case "project":
			switch key {
			case "name":
				if info.Name == "" {
					info.Name = pythonUnquoteTOML(val)
				}
			case "version":
				if info.Version == "" {
					info.Version = pythonUnquoteTOML(val)
				}
			case "dependencies":
				for _, spec := range pythonParseStringArray(val) {
					if req, ok := pythonParsePEP508(spec, "direct"); ok {
						info.Dependencies = append(info.Dependencies, req)
					}
				}
			}
		case "project.optional-dependencies", "dependency-groups":
			scope := "dev"
			for _, spec := range pythonParseStringArray(val) {
				if req, ok := pythonParsePEP508(spec, scope); ok {
					info.Dependencies = append(info.Dependencies, req)
				}
			}
		case "tool.poetry":
			switch key {
			case "name":
				if info.Name == "" {
					info.Name = pythonUnquoteTOML(val)
				}
			case "version":
				if info.Version == "" {
					info.Version = pythonUnquoteTOML(val)
				}
			}
		case "tool.poetry.dependencies":
			depName := pythonUnquoteTOML(key)
			if strings.EqualFold(depName, "python") || !isSafePythonPkgName(depName) {
				continue
			}
			info.Dependencies = append(info.Dependencies, pythonRequirement{
				Name:    depName,
				Version: pythonExtractPoetryVersion(val),
				Scope:   "direct",
			})
		case "tool.poetry.dev-dependencies", "tool.poetry.group.dev.dependencies", "tool.poetry.group.test.dependencies":
			depName := pythonUnquoteTOML(key)
			if strings.EqualFold(depName, "python") || !isSafePythonPkgName(depName) {
				continue
			}
			info.Dependencies = append(info.Dependencies, pythonRequirement{
				Name:    depName,
				Version: pythonExtractPoetryVersion(val),
				Scope:   "dev",
			})
		case "tool.uv.workspace":
			if key == "members" {
				info.WorkspaceMembers = append(info.WorkspaceMembers, pythonParseStringArray(val)...)
			}
		}
	}
	return info
}

func pythonExtractPoetryVersion(rawVal string) string {
	val := strings.TrimSpace(rawVal)
	if strings.HasPrefix(val, "{") {
		s := strings.TrimPrefix(val, "{")
		if end := strings.LastIndexByte(s, '}'); end >= 0 {
			s = s[:end]
		}
		for _, part := range pythonSplitTopLevelCommas(s) {
			k, v, ok := pythonSplitKeyValue(part)
			if ok && pythonUnquoteTOML(k) == "version" {
				return pythonUnquoteTOML(v)
			}
		}
		return ""
	}
	return pythonUnquoteTOML(val)
}

// ParsePythonRequirements parses a requirements.txt file into direct requirement specs.
func ParsePythonRequirements(content string) []pythonRequirement {
	lines := pythonSplitLines(content)
	var reqs []pythonRequirement
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
			line = strings.TrimSpace(strings.TrimSuffix(line, `\`)) + " " + strings.TrimSpace(lines[i+1])
			i++
		}
		if hash := strings.IndexByte(line, '#'); hash >= 0 {
			line = strings.TrimSpace(line[:hash])
		}
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}
		// Strip trailing pip flags like `--hash=sha256:...`.
		if idx := strings.Index(line, " --"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if req, ok := pythonParsePEP508(line, "direct"); ok {
			reqs = append(reqs, req)
		}
	}
	return reqs
}

func isSafePythonPkgName(name string) bool {
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return false
		}
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\:`) || strings.Contains(name, "..") {
		return false
	}
	hasAlphaNum := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			hasAlphaNum = true
			continue
		}
		if c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return hasAlphaNum
}

func pythonParsePEP508(spec, scope string) (pythonRequirement, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return pythonRequirement{}, false
	}
	// Strip environment marker after ';'.
	if semi := strings.IndexByte(s, ';'); semi >= 0 {
		s = strings.TrimSpace(s[:semi])
	}
	if s == "" {
		return pythonRequirement{}, false
	}

	// Direct URL reference: "pkg @ https://..."
	if at := strings.Index(s, " @ "); at > 0 {
		left := strings.TrimSpace(s[:at])
		if br := strings.IndexByte(left, '['); br >= 0 {
			left = strings.TrimSpace(left[:br])
		}
		if !isSafePythonPkgName(left) {
			return pythonRequirement{}, false
		}
		return pythonRequirement{
			Name:    left,
			Version: strings.TrimSpace(s[at+3:]),
			Scope:   scope,
		}, true
	}

	// Parse package name up to '[', whitespace, '(', or version comparator.
	endName := 0
	for endName < len(s) {
		c := s[endName]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			endName++
			continue
		}
		break
	}
	name := strings.TrimSpace(s[:endName])
	if !isSafePythonPkgName(name) {
		return pythonRequirement{}, false
	}
	if endName < len(s) {
		switch s[endName] {
		case ' ', '\t', '[', '(', '=', '<', '>', '!', '~':
		default:
			return pythonRequirement{}, false
		}
	}

	rest := strings.TrimSpace(s[endName:])
	// Skip optional extras: [standard,dev]
	if strings.HasPrefix(rest, "[") {
		if closeBr := strings.IndexByte(rest, ']'); closeBr >= 0 {
			rest = strings.TrimSpace(rest[closeBr+1:])
		}
	}
	// Unwrap optional parentheses around version specifier: (>=2.0)
	if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
		rest = strings.TrimSpace(rest[1 : len(rest)-1])
	}
	// Clean exact pin "==" to bare version when no comma constraints follow.
	if strings.HasPrefix(rest, "==") && !strings.Contains(rest, ",") {
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "=="))
	}

	return pythonRequirement{
		Name:    name,
		Version: rest,
		Scope:   scope,
	}, true
}

func pythonNormalizePkgName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' || c == '_' || c == '.' {
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
			continue
		}
		b.WriteByte(c)
		lastDash = false
	}
	return b.String()
}

func pythonFindPackageInSitePackages(sitePackages, pkgName string) string {
	sitePackages = strings.TrimSpace(sitePackages)
	pkgName = strings.TrimSpace(pkgName)
	if sitePackages == "" || !isSafePythonPkgName(pkgName) {
		return ""
	}
	cleanSP := filepath.Clean(sitePackages)
	lower := strings.ToLower(pkgName)
	underscored := strings.ReplaceAll(lower, "-", "_")
	candidates := []string{
		filepath.Clean(filepath.Join(cleanSP, underscored)),
		filepath.Clean(filepath.Join(cleanSP, lower)),
		filepath.Clean(filepath.Join(cleanSP, pkgName)),
	}
	for _, cand := range candidates {
		if !isStrictlyWithinDir(cleanSP, cand) {
			continue
		}
		if pythonDirExists(cand) {
			return cand
		}
	}
	for _, pyFile := range []string{
		filepath.Clean(filepath.Join(cleanSP, underscored+".py")),
		filepath.Clean(filepath.Join(cleanSP, lower+".py")),
	} {
		if !isStrictlyWithinDir(cleanSP, pyFile) {
			continue
		}
		if fileExists(pyFile) {
			return pyFile
		}
	}
	return ""
}

func pythonDirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func pythonSplitLines(s string) []string {
	var lines []string
	scanner := bufio.NewScanner(strings.NewReader(s))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines
}

func pythonStripTOMLComment(line string) string {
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

func pythonSplitKeyValue(line string) (key, val string, ok bool) {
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

func pythonHasUnclosedBrackets(s string) bool {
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

func pythonParseStringArray(raw string) []string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") {
		return nil
	}
	s = strings.TrimPrefix(s, "[")
	if end := strings.LastIndexByte(s, ']'); end >= 0 {
		s = s[:end]
	}
	parts := pythonSplitTopLevelCommas(s)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		v := pythonUnquoteTOML(part)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func pythonSplitTopLevelCommas(s string) []string {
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

func pythonUnquoteTOML(s string) string {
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

func (p *PythonProvider) runCommandOutput(ctx context.Context, workDir string, extraEnv map[string]string, bin string, args ...string) ([]byte, error) {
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

func (p *PythonProvider) runCommandStream(ctx context.Context, workDir string, extraEnv map[string]string, out io.Writer, bin string, args ...string) error {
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

func (p *PythonProvider) buildEnv(extra map[string]string) []string {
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
