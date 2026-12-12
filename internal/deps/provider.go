package deps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Sentinel errors returned by Manager and BuildProvider implementations.
var (
	ErrProviderNotFound = errors.New("deps: provider not found")
	ErrNotSupported     = errors.New("deps: operation not supported by provider")
	ErrInvalidAction    = errors.New("deps: unknown build action")
)

// ModuleDescriptor identifies a detected build module or workspace root.
type ModuleDescriptor struct {
	ProviderID   string             `json:"provider_id"`            // "go" | "maven" | "gradle" | "node" | "cargo" | "python"
	DisplayName  string             `json:"display_name,omitempty"` // e.g. "Go Modules"
	Name         string             `json:"name"`                   // module path or artifactId
	Version      string             `json:"version,omitempty"`      // e.g. Go version "1.27.3" or Maven project version
	RootDir      string             `json:"root_dir"`               // module directory on disk
	ManifestPath string             `json:"manifest_path"`          // e.g. /abs/path/go.mod or pom.xml
	Children     []ModuleDescriptor `json:"children,omitempty"`     // go.work members, Maven <modules>, etc.
	Profiles     []string           `json:"profiles,omitempty"`     // Maven profiles / build tags
}

// VulnAlert represents a known security vulnerability affecting a dependency.
type VulnAlert struct {
	ID           string   `json:"id"` // e.g. "GO-2025-1234" or "CVE-..."
	Aliases      []string `json:"aliases,omitempty"`
	Summary      string   `json:"summary"`
	Module       string   `json:"module,omitempty"`
	FoundVersion string   `json:"found_version,omitempty"`
	FixedVersion string   `json:"fixed_version,omitempty"`
	CallStack    []string `json:"call_stack,omitempty"`
}

// DependencyNode represents a node in a module's dependency graph.
type DependencyNode struct {
	ID            string            `json:"id"`
	Group         string            `json:"group,omitempty"`
	Name          string            `json:"name"`
	Version       string            `json:"version,omitempty"`
	LatestVersion string            `json:"latest_version,omitempty"`
	Replace       string            `json:"replace,omitempty"`
	Direct        bool              `json:"direct,omitempty"`
	Scope         string            `json:"scope,omitempty"`        // "direct"|"indirect"|"compile"|"test"|"runtime"|"provided"|"dev"
	LocalPath     string            `json:"local_path,omitempty"`   // local dir or .jar path
	SourcesPath   string            `json:"sources_path,omitempty"` // e.g. -sources.jar
	Vulns         []VulnAlert       `json:"vulns,omitempty"`
	Children      []*DependencyNode `json:"children,omitempty"`
}

// ToolchainEnv describes the resolved build toolchain environment.
type ToolchainEnv struct {
	Tool     string            `json:"tool,omitempty"`
	Version  string            `json:"version,omitempty"`
	Home     string            `json:"home,omitempty"`      // GOROOT / JAVA_HOME
	CacheDir string            `json:"cache_dir,omitempty"` // GOMODCACHE / ~/.m2/repository
	Vars     map[string]string `json:"vars,omitempty"`      // GOPROXY, GOPRIVATE, settings.xml, etc.
}

// DependencyGraph is a resolved snapshot of a module's dependencies and toolchain environment.
type DependencyGraph struct {
	ProviderID string            `json:"provider_id"`
	Module     ModuleDescriptor  `json:"module"`
	LoadedAt   time.Time         `json:"loaded_at"`
	FromCache  bool              `json:"from_cache,omitempty"`
	Env        ToolchainEnv      `json:"env,omitempty"`
	Nodes      []*DependencyNode `json:"nodes,omitempty"`
	Vulns      []VulnAlert       `json:"vulns,omitempty"`
}

// ExternalLibRoot represents a browsable read-only SDK or external library root.
type ExternalLibRoot struct {
	ProviderID string            `json:"provider_id"`
	Label      string            `json:"label"`           // e.g. "Go 1.27.3 SDK", "Go Modules (42)", "Maven: ..."
	Group      string            `json:"group,omitempty"` // grouping header e.g. "Go SDK", "Go Modules", "Maven"
	Kind       string            `json:"kind"`            // "dir" | "zip"
	Path       string            `json:"path"`            // local dir or .jar/.zip path
	ReadOnly   bool              `json:"read_only"`
	SubItems   []ExternalLibRoot `json:"sub_items,omitempty"` // optional nested modules under a group node
}

// BuildAction describes an executable build or dependency action supported by a provider.
type BuildAction struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	Group          string `json:"group,omitempty"` // "sync" | "lifecycle" | "audit" | "scripts"
	Description    string `json:"description,omitempty"`
	NeedsLSPReload bool   `json:"needs_lsp_reload,omitempty"`
}

// ActionOpts supplies optional parameters when executing a BuildAction.
type ActionOpts struct {
	Profiles  []string          `json:"profiles,omitempty"`
	SkipTests bool              `json:"skip_tests,omitempty"`
	Offline   bool              `json:"offline,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	ExtraArgs []string          `json:"extra_args,omitempty"`
}

// OutdatedDep describes a dependency for which a newer version is available.
type OutdatedDep struct {
	ID      string `json:"id"`
	Current string `json:"current"`
	Latest  string `json:"latest"`
	Direct  bool   `json:"direct,omitempty"`
}

// BuildProvider is the core abstraction implemented by each build ecosystem.
type BuildProvider interface {
	ID() string
	DisplayName() string
	Detect(root string) ([]ModuleDescriptor, bool)
	LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error)
	ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error)
	Actions(mod ModuleDescriptor) []BuildAction
	RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error
	CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error)
}

// VulnChecker is an optional interface implemented by providers that support vulnerability auditing.
type VulnChecker interface {
	CheckVulns(ctx context.Context, mod ModuleDescriptor) ([]VulnAlert, error)
}

// DepUpgrader is an optional interface implemented by providers that support upgrading a dependency.
type DepUpgrader interface {
	UpgradeDep(ctx context.Context, mod ModuleDescriptor, depID, version string, out io.Writer) error
}

// IsManifestFile reports whether path refers to a recognized build manifest file and returns
// its corresponding provider ID.
func IsManifestFile(path string) (providerID string, ok bool) {
	base := strings.TrimSpace(path)
	if base == "" {
		return "", false
	}
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	switch base {
	case "go.mod", "go.work":
		return "go", true
	case "pom.xml":
		return "maven", true
	case "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts":
		return "gradle", true
	case "Cargo.toml":
		return "cargo", true
	case "package.json", "pnpm-workspace.yaml":
		return "node", true
	case "pyproject.toml", "requirements.txt":
		return "python", true
	default:
		return "", false
	}
}

// Manager coordinates multiple BuildProvider implementations and manages persistent
// on-disk dependency graph snapshots.
type Manager struct {
	mu        sync.RWMutex
	cacheDir  string
	order     []string
	providers map[string]BuildProvider
}

// NewManager creates a Manager using cacheDir for JSON graph snapshots and registers any
// supplied providers. When cacheDir is empty, a directory inside os.TempDir() is used.
func NewManager(cacheDir string, providers ...BuildProvider) *Manager {
	if strings.TrimSpace(cacheDir) == "" {
		cacheDir = filepath.Join(os.TempDir(), "gode-deps-cache")
	}
	m := &Manager{
		cacheDir:  filepath.Clean(cacheDir),
		providers: make(map[string]BuildProvider, len(providers)),
	}
	for _, p := range providers {
		m.Register(p)
	}
	return m
}

// Register adds or replaces a BuildProvider in the manager.
func (m *Manager) Register(p BuildProvider) {
	if p == nil {
		return
	}
	id := strings.TrimSpace(p.ID())
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.providers[id]; !exists {
		m.order = append(m.order, id)
	}
	m.providers[id] = p
}

// Provider returns the registered provider for id, if present.
func (m *Manager) Provider(id string) (BuildProvider, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.providers[id]
	return p, ok
}

// Providers returns all registered providers in registration order.
func (m *Manager) Providers() []BuildProvider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]BuildProvider, 0, len(m.order))
	for _, id := range m.order {
		if p, ok := m.providers[id]; ok {
			out = append(out, p)
		}
	}
	return out
}

// DetectAll runs Detect across all registered providers for root and aggregates all discovered modules.
func (m *Manager) DetectAll(root string) []ModuleDescriptor {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	cleanRoot := filepath.Clean(root)
	var all []ModuleDescriptor
	for _, p := range m.Providers() {
		mods, ok := p.Detect(cleanRoot)
		if !ok || len(mods) == 0 {
			continue
		}
		for _, mod := range mods {
			if mod.ProviderID == "" {
				mod.ProviderID = p.ID()
			}
			if mod.DisplayName == "" {
				mod.DisplayName = p.DisplayName()
			}
			all = append(all, mod)
		}
	}
	return all
}

// LoadCachedGraph loads a previously saved DependencyGraph snapshot from disk with FromCache set to true.
func (m *Manager) LoadCachedGraph(mod ModuleDescriptor) (*DependencyGraph, bool) {
	if strings.TrimSpace(mod.ProviderID) == "" {
		return nil, false
	}
	data, err := os.ReadFile(m.cachePath(mod))
	if err != nil {
		return nil, false
	}
	var graph DependencyGraph
	if err := json.Unmarshal(data, &graph); err != nil {
		return nil, false
	}
	graph.FromCache = true
	return &graph, true
}

// SaveCachedGraph atomically writes graph as a JSON snapshot in the manager's cache directory.
func (m *Manager) SaveCachedGraph(graph *DependencyGraph) error {
	if graph == nil {
		return errors.New("deps: cannot save nil dependency graph")
	}
	mod := graph.Module
	pid := strings.TrimSpace(graph.ProviderID)
	if pid == "" {
		pid = strings.TrimSpace(mod.ProviderID)
	}
	if pid == "" {
		return errors.New("deps: cannot save dependency graph without provider_id")
	}
	mod.ProviderID = pid

	snapshot := *graph
	snapshot.ProviderID = pid
	snapshot.Module = mod
	snapshot.FromCache = false
	if snapshot.LoadedAt.IsZero() {
		snapshot.LoadedAt = time.Now().UTC()
	}

	payload, err := json.MarshalIndent(&snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("deps: marshal dependency graph: %w", err)
	}

	if err := os.MkdirAll(m.cacheDir, 0o755); err != nil {
		return fmt.Errorf("deps: create cache dir: %w", err)
	}

	target := m.cachePath(mod)
	tmp, err := os.CreateTemp(m.cacheDir, ".tmp-graph-*.json")
	if err != nil {
		return fmt.Errorf("deps: create temp cache file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("deps: write temp cache file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("deps: sync temp cache file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("deps: close temp cache file: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("deps: commit cache file: %w", err)
	}
	cleanup = false
	return nil
}

// LoadGraph loads a fresh DependencyGraph from the matching provider and persists it to disk cache.
func (m *Manager) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	p, ok := m.Provider(mod.ProviderID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, mod.ProviderID)
	}
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		return nil, err
	}
	if graph == nil {
		return nil, nil
	}
	if graph.ProviderID == "" {
		graph.ProviderID = p.ID()
	}
	if graph.Module.ProviderID == "" {
		graph.Module.ProviderID = graph.ProviderID
	}
	if graph.Module.RootDir == "" {
		graph.Module.RootDir = mod.RootDir
	}
	if graph.Module.ManifestPath == "" {
		graph.Module.ManifestPath = mod.ManifestPath
	}
	if graph.LoadedAt.IsZero() {
		graph.LoadedAt = time.Now().UTC()
	}
	graph.FromCache = false
	_ = m.SaveCachedGraph(graph)
	return graph, nil
}

// ExternalLibraries aggregates external library roots across all supplied modules.
func (m *Manager) ExternalLibraries(ctx context.Context, mods []ModuleDescriptor) ([]ExternalLibRoot, error) {
	if len(mods) == 0 {
		return nil, nil
	}
	var (
		roots []ExternalLibRoot
		errs  []error
		seen  = make(map[string]struct{})
	)
	for _, mod := range mods {
		if err := ctx.Err(); err != nil {
			return roots, err
		}
		p, ok := m.Provider(mod.ProviderID)
		if !ok {
			errs = append(errs, fmt.Errorf("%w: %q", ErrProviderNotFound, mod.ProviderID))
			continue
		}
		libs, err := p.ExternalLibraries(ctx, mod)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, lib := range libs {
			if lib.ProviderID == "" {
				lib.ProviderID = p.ID()
			}
			// Deduplicate identical leaf roots (such as shared SDK entries across modules).
			if len(lib.SubItems) == 0 {
				key := lib.ProviderID + "\x00" + lib.Group + "\x00" + lib.Label + "\x00" + lib.Kind + "\x00" + canonicalPathKey(lib.Path)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			roots = append(roots, lib)
		}
	}
	return roots, errors.Join(errs...)
}

// Actions returns the build actions exposed by mod's provider.
func (m *Manager) Actions(mod ModuleDescriptor) []BuildAction {
	p, ok := m.Provider(mod.ProviderID)
	if !ok {
		return nil
	}
	return p.Actions(mod)
}

// RunAction executes actionID on mod's provider, streaming output to out.
func (m *Manager) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	p, ok := m.Provider(mod.ProviderID)
	if !ok {
		return fmt.Errorf("%w: %q", ErrProviderNotFound, mod.ProviderID)
	}
	return p.RunAction(ctx, mod, actionID, opts, out)
}

// CheckUpdates queries mod's provider for available dependency updates.
func (m *Manager) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	p, ok := m.Provider(mod.ProviderID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, mod.ProviderID)
	}
	return p.CheckUpdates(ctx, mod)
}

// CheckVulns runs a vulnerability audit if mod's provider implements VulnChecker.
func (m *Manager) CheckVulns(ctx context.Context, mod ModuleDescriptor) ([]VulnAlert, error) {
	p, ok := m.Provider(mod.ProviderID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, mod.ProviderID)
	}
	vc, ok := p.(VulnChecker)
	if !ok {
		return nil, fmt.Errorf("%w: provider %q does not implement vulnerability checking", ErrNotSupported, mod.ProviderID)
	}
	return vc.CheckVulns(ctx, mod)
}

// UpgradeDep upgrades depID to version if mod's provider implements DepUpgrader.
func (m *Manager) UpgradeDep(ctx context.Context, mod ModuleDescriptor, depID, version string, out io.Writer) error {
	p, ok := m.Provider(mod.ProviderID)
	if !ok {
		return fmt.Errorf("%w: %q", ErrProviderNotFound, mod.ProviderID)
	}
	du, ok := p.(DepUpgrader)
	if !ok {
		return fmt.Errorf("%w: provider %q does not implement dependency upgrades", ErrNotSupported, mod.ProviderID)
	}
	return du.UpgradeDep(ctx, mod, depID, version, out)
}

func (m *Manager) cachePath(mod ModuleDescriptor) string {
	pid := sanitizeCacheToken(mod.ProviderID)
	if pid == "" {
		pid = "unknown"
	}
	h := sha256.New()
	_, _ = io.WriteString(h, mod.ProviderID)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, canonicalPathKey(mod.RootDir))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, canonicalPathKey(mod.ManifestPath))
	sum := hex.EncodeToString(h.Sum(nil))
	return filepath.Join(m.cacheDir, pid+"-"+sum[:24]+".json")
}

func sanitizeCacheToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func canonicalPathKey(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.ToSlash(filepath.Clean(p))
}
