package deps

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	gradleProviderID          = "gradle"
	gradleProviderDisplayName = "Gradle"
)

var _ BuildProvider = (*GradleProvider)(nil)

// GradleProvider implements BuildProvider for Gradle (Groovy and Kotlin DSL) projects.
type GradleProvider struct {
	// EnvOverrides optionally supplies extra environment variables (e.g. JAVA_HOME, GRADLE_USER_HOME)
	// merged on top of os.Environ() for every Gradle command.
	EnvOverrides func() map[string]string

	// GradleBin optionally overrides the fallback "gradle" binary when no wrapper is present.
	// Defaults to "gradle".
	GradleBin string

	// GradleUserHome optionally overrides GRADLE_USER_HOME (defaults to $GRADLE_USER_HOME or ~/.gradle).
	GradleUserHome string
}

// NewGradleProvider constructs a GradleProvider with default settings.
func NewGradleProvider() *GradleProvider {
	return &GradleProvider{}
}

// ID returns "gradle".
func (p *GradleProvider) ID() string {
	return gradleProviderID
}

// DisplayName returns "Gradle".
func (p *GradleProvider) DisplayName() string {
	return gradleProviderDisplayName
}

func (p *GradleProvider) gradleUserHomeDir() string {
	if h := strings.TrimSpace(p.GradleUserHome); h != "" {
		return filepath.Clean(h)
	}
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); overrides != nil {
			if h := strings.TrimSpace(overrides["GRADLE_USER_HOME"]); h != "" {
				return filepath.Clean(h)
			}
		}
	}
	if h := strings.TrimSpace(os.Getenv("GRADLE_USER_HOME")); h != "" {
		return filepath.Clean(h)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".gradle")
	}
	return ""
}

func (p *GradleProvider) gradleCacheFilesDir() string {
	userHome := p.gradleUserHomeDir()
	if userHome == "" {
		return ""
	}
	return filepath.Join(userHome, "caches", "modules-2", "files-2.1")
}

func (p *GradleProvider) javaHomeDir() string {
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); overrides != nil {
			if h := strings.TrimSpace(overrides["JAVA_HOME"]); h != "" {
				return h
			}
		}
	}
	return strings.TrimSpace(os.Getenv("JAVA_HOME"))
}

func (p *GradleProvider) gradleCommand(workDir string) (bin string, isWrapper bool) {
	if wrapper, ok := gradleFindWrapper(workDir, runtime.GOOS); ok {
		return wrapper, true
	}
	if b := strings.TrimSpace(p.GradleBin); b != "" {
		return b, false
	}
	return "gradle", false
}

func gradleFindWrapper(workDir, goos string) (string, bool) {
	cleanDir := filepath.Clean(strings.TrimSpace(workDir))
	if cleanDir == "" || cleanDir == "." {
		return "", false
	}
	names := []string{"gradlew"}
	if goos == "windows" {
		names = []string{"gradlew.bat", "gradlew"}
	}

	cur := cleanDir
	for depth := 0; depth <= 2; depth++ {
		for _, name := range names {
			cand := filepath.Join(cur, name)
			if fileExists(cand) {
				return cand, true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		// Only walk up to a parent that actually hosts a Gradle settings file.
		if !fileExists(filepath.Join(parent, "settings.gradle.kts")) && !fileExists(filepath.Join(parent, "settings.gradle")) {
			break
		}
		cur = parent
	}
	return "", false
}

// Detect inspects root using pure-Go parsing of settings.gradle(.kts) and build.gradle(.kts).
func (p *GradleProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, false
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	if mod, ok := gradleDetectDir(cleanRoot); ok {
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
		if mod, ok := gradleDetectDir(subDir); ok {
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

func gradleDetectDir(dir string) (ModuleDescriptor, bool) {
	settingsPath := gradleFirstExisting(
		filepath.Join(dir, "settings.gradle.kts"),
		filepath.Join(dir, "settings.gradle"),
	)
	buildPath := gradleFirstExisting(
		filepath.Join(dir, "build.gradle.kts"),
		filepath.Join(dir, "build.gradle"),
	)
	if settingsPath == "" && buildPath == "" {
		return ModuleDescriptor{}, false
	}

	name := filepath.Base(dir)
	var version string
	var children []ModuleDescriptor

	if settingsPath != "" {
		if data, err := os.ReadFile(settingsPath); err == nil {
			settings := gradleParseSettings(string(data))
			if settings.RootProjectName != "" {
				name = settings.RootProjectName
			}
			children = gradleBuildSubprojectDescriptors(dir, settings)
		}
	}
	if buildPath != "" {
		if data, err := os.ReadFile(buildPath); err == nil {
			version = gradleExtractProjectVersion(string(data))
		}
	}

	manifestPath := buildPath
	if manifestPath == "" || (settingsPath != "" && len(children) > 0) {
		manifestPath = settingsPath
	}
	if manifestPath == "" {
		manifestPath = buildPath
	}

	return ModuleDescriptor{
		ProviderID:   gradleProviderID,
		DisplayName:  gradleProviderDisplayName,
		Name:         name,
		Version:      version,
		RootDir:      filepath.Clean(dir),
		ManifestPath: filepath.Clean(manifestPath),
		Children:     children,
	}, true
}

func gradleFirstExisting(paths ...string) string {
	for _, p := range paths {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

// LoadGraph runs `<gradle> dependencies --configuration runtimeClasspath -q` and parses the tree
// via ParseGradleDependencyTree, mapping artifacts to the Gradle module cache (including -sources.jar).
// When gradle cannot be executed, it gracefully falls back to parsing build.gradle(.kts) directly.
func (p *GradleProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: gradle module root directory is empty")
	}

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = gradleProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = gradleProviderDisplayName
	}
	if resolvedMod.RootDir == "" {
		resolvedMod.RootDir = workDir
	}

	cacheDir := p.gradleCacheFilesDir()
	bin, isWrapper := p.gradleCommand(workDir)
	toolName := "gradle"
	if isWrapper {
		toolName = "gradlew"
	}

	var nodes []*DependencyNode
	out, err := p.runCommandOutput(ctx, workDir, nil, bin, "dependencies", "--configuration", "runtimeClasspath", "-q")
	if err == nil && len(bytes.TrimSpace(out)) > 0 {
		nodes = ParseGradleDependencyTree(string(out), cacheDir)
	}

	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Graceful fallback: parse build.gradle(.kts) directly when gradle is unavailable or returned no tree.
	if len(nodes) == 0 {
		buildFile := gradleFirstExisting(
			filepath.Join(workDir, "build.gradle.kts"),
			filepath.Join(workDir, "build.gradle"),
		)
		if buildFile == "" && mod.ManifestPath != "" {
			base := filepath.Base(mod.ManifestPath)
			if base == "build.gradle" || base == "build.gradle.kts" {
				buildFile = mod.ManifestPath
			}
		}
		if buildFile != "" {
			if data, readErr := os.ReadFile(buildFile); readErr == nil {
				nodes = gradleParseBuildScriptDeps(string(data), cacheDir)
			}
		}
	}

	return &DependencyGraph{
		ProviderID: gradleProviderID,
		Module:     resolvedMod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     toolName,
			Home:     p.javaHomeDir(),
			CacheDir: cacheDir,
		},
		Nodes: nodes,
	}, nil
}

// ExternalLibraries wraps cached -sources.jar (preferred) or .jar archives discovered by LoadGraph
// as read-only "zip" roots under a "Gradle Libraries (N)" group.
func (p *GradleProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		return nil, err
	}
	if graph == nil {
		return nil, nil
	}

	seen := make(map[string]struct{})
	var subs []ExternalLibRoot

	var walk func(nodes []*DependencyNode)
	walk = func(nodes []*DependencyNode) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			archivePath := strings.TrimSpace(n.SourcesPath)
			if archivePath == "" {
				archivePath = strings.TrimSpace(n.LocalPath)
			}
			if archivePath != "" && gradleIsArchivePath(archivePath) {
				key := canonicalPathKey(archivePath)
				if _, dup := seen[key]; !dup {
					seen[key] = struct{}{}
					label := n.ID
					if label == "" {
						label = n.Name
					}
					if n.Version != "" && !strings.HasSuffix(label, ":"+n.Version) {
						label = label + ":" + n.Version
					}
					subs = append(subs, ExternalLibRoot{
						ProviderID: gradleProviderID,
						Group:      "Gradle",
						Label:      label,
						Kind:       "zip",
						Path:       filepath.Clean(archivePath),
						ReadOnly:   true,
					})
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

	return []ExternalLibRoot{
		{
			ProviderID: gradleProviderID,
			Group:      "Gradle",
			Label:      fmt.Sprintf("Gradle Libraries (%d)", len(subs)),
			Kind:       "dir",
			Path:       graph.Env.CacheDir,
			ReadOnly:   true,
			SubItems:   subs,
		},
	}, nil
}

func gradleIsArchivePath(p string) bool {
	lower := strings.ToLower(p)
	return strings.HasSuffix(lower, ".jar") || strings.HasSuffix(lower, ".zip") || strings.HasSuffix(lower, ".aar")
}

// Actions returns the supported Gradle lifecycle and sync actions.
func (p *GradleProvider) Actions(_ ModuleDescriptor) []BuildAction {
	return []BuildAction{
		{
			ID:             "refresh",
			Label:          "Refresh Dependencies (--refresh-dependencies)",
			Group:          "sync",
			Description:    "Force Gradle to refresh cached dependencies from repositories",
			NeedsLSPReload: true,
		},
		{
			ID:             "clean",
			Label:          "Clean (clean)",
			Group:          "lifecycle",
			Description:    "Delete the build directory",
			NeedsLSPReload: false,
		},
		{
			ID:             "compileJava",
			Label:          "Compile Java (compileJava)",
			Group:          "lifecycle",
			Description:    "Compile main Java source files",
			NeedsLSPReload: false,
		},
		{
			ID:             "test",
			Label:          "Test (test)",
			Group:          "lifecycle",
			Description:    "Run unit tests",
			NeedsLSPReload: false,
		},
		{
			ID:             "assemble",
			Label:          "Assemble (assemble)",
			Group:          "lifecycle",
			Description:    "Assemble the outputs of this project",
			NeedsLSPReload: false,
		},
		{
			ID:             "build",
			Label:          "Build (build)",
			Group:          "lifecycle",
			Description:    "Assemble and test this project",
			NeedsLSPReload: false,
		},
	}
}

// RunAction executes a named Gradle action, honoring opts.Offline (--offline) and opts.SkipTests (-x test).
func (p *GradleProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: gradle module root directory is empty")
	}

	var args []string
	switch actionID {
	case "refresh":
		args = []string{"dependencies", "--refresh-dependencies"}
	case "clean":
		args = []string{"clean"}
	case "compileJava":
		args = []string{"compileJava"}
	case "test":
		args = []string{"test"}
	case "assemble":
		args = []string{"assemble"}
	case "build":
		args = []string{"build"}
	default:
		return fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
	}

	if opts.Offline {
		args = append(args, "--offline")
	}
	if opts.SkipTests {
		args = append(args, "-x", "test")
	}
	if len(opts.ExtraArgs) > 0 {
		args = append(args, opts.ExtraArgs...)
	}

	bin, _ := p.gradleCommand(workDir)
	return p.runCommandStream(ctx, workDir, opts.Env, out, bin, args...)
}

// CheckUpdates returns ErrNotSupported because Gradle has no built-in dependency update checker.
func (p *GradleProvider) CheckUpdates(_ context.Context, _ ModuleDescriptor) ([]OutdatedDep, error) {
	return nil, ErrNotSupported
}

// ParseGradleDependencyTree parses the ASCII dependency tree emitted by `gradle dependencies`
// and resolves matching cached .jar and -sources.jar files under gradleCacheDir
// (accepting either ~/.gradle or ~/.gradle/caches/modules-2/files-2.1).
func ParseGradleDependencyTree(raw string, gradleCacheDir string) []*DependencyNode {
	filesDir := gradleResolveCacheFilesDir(gradleCacheDir)

	var (
		roots        []*DependencyNode
		stack        []*DependencyNode
		currentScope = "runtime"
	)

	scanner := bufio.NewScanner(strings.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r\n")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		// Detect configuration headers like "runtimeClasspath - Runtime classpath...".
		if !strings.HasPrefix(line, "+") && !strings.HasPrefix(line, `\`) && !strings.HasPrefix(line, "|") && !strings.HasPrefix(line, " ") {
			if cfgName, _, hasDash := strings.Cut(trimmed, " - "); hasDash && !strings.Contains(cfgName, " ") {
				currentScope = gradleScopeFromConfiguration(cfgName)
				stack = nil
				continue
			}
		}

		depth, coordText, ok := gradleParseTreeLine(line)
		if !ok {
			continue
		}
		node := gradleBuildNodeFromCoord(coordText, depth == 0, currentScope, filesDir)
		if node == nil {
			continue
		}

		if depth == 0 || len(stack) == 0 {
			roots = append(roots, node)
			stack = []*DependencyNode{node}
			continue
		}

		parentIdx := depth - 1
		if parentIdx >= len(stack) {
			parentIdx = len(stack) - 1
		}
		stack[parentIdx].Children = append(stack[parentIdx].Children, node)

		if depth < len(stack) {
			stack = stack[:depth+1]
			stack[depth] = node
		} else {
			stack = append(stack, node)
		}
	}

	return roots
}

func gradleScopeFromConfiguration(cfg string) string {
	lower := strings.ToLower(strings.TrimSpace(cfg))
	switch {
	case strings.Contains(lower, "test"):
		return "test"
	case strings.Contains(lower, "compileonly"):
		return "provided"
	case strings.Contains(lower, "compile"):
		return "compile"
	default:
		return "runtime"
	}
}

func gradleParseTreeLine(line string) (depth int, coord string, ok bool) {
	markers := []string{"+--- ", `\--- `, "├─── ", "└─── "}
	bestIdx := -1
	bestLen := 0
	for _, m := range markers {
		if idx := strings.Index(line, m); idx >= 0 {
			if bestIdx < 0 || idx < bestIdx {
				bestIdx = idx
				bestLen = len(m)
			}
		}
	}
	if bestIdx < 0 {
		return 0, "", false
	}

	prefix := line[:bestIdx]
	cols := 0
	for _, r := range prefix {
		switch r {
		case ' ', '|', '│':
			cols++
		default:
			return 0, "", false
		}
	}
	depth = cols / 5
	coord = strings.TrimSpace(line[bestIdx+bestLen:])
	if coord == "" {
		return 0, "", false
	}
	return depth, coord, true
}

func gradleBuildNodeFromCoord(rawCoord string, direct bool, scope string, cacheFilesDir string) *DependencyNode {
	clean := gradleStripCoordMarkers(rawCoord)
	if clean == "" {
		return nil
	}

	// Local Gradle project dependency (e.g., "project :core").
	if strings.HasPrefix(clean, "project ") {
		projPath := strings.TrimSpace(strings.TrimPrefix(clean, "project "))
		if projPath == "" {
			return nil
		}
		id := "project:" + strings.TrimPrefix(projPath, ":")
		return &DependencyNode{
			ID:     id,
			Name:   projPath,
			Direct: direct,
			Scope:  "project",
		}
	}

	var group, artifact, version string
	if left, right, hasArrow := strings.Cut(clean, " -> "); hasArrow {
		left = strings.TrimSpace(left)
		right = gradleStripCoordMarkers(strings.TrimSpace(right))
		rightParts := strings.Split(right, ":")
		if len(rightParts) >= 3 {
			// Full dependency substitution: old -> newGroup:newArtifact:newVersion
			group = strings.TrimSpace(rightParts[0])
			artifact = strings.TrimSpace(rightParts[1])
			version = strings.TrimSpace(rightParts[2])
		} else {
			leftParts := strings.Split(left, ":")
			if len(leftParts) < 2 {
				return nil
			}
			group = strings.TrimSpace(leftParts[0])
			artifact = strings.TrimSpace(leftParts[1])
			version = right
		}
	} else {
		parts := strings.Split(clean, ":")
		if len(parts) < 2 {
			return nil
		}
		group = strings.TrimSpace(parts[0])
		artifact = strings.TrimSpace(parts[1])
		if len(parts) >= 3 {
			version = strings.TrimSpace(parts[2])
		}
	}

	if group == "" || artifact == "" {
		return nil
	}

	localPath, sourcesPath := gradleFindCachedArtifact(cacheFilesDir, group, artifact, version)
	return &DependencyNode{
		ID:          group + ":" + artifact,
		Group:       group,
		Name:        artifact,
		Version:     version,
		Direct:      direct,
		Scope:       scope,
		LocalPath:   localPath,
		SourcesPath: sourcesPath,
	}
}

func gradleStripCoordMarkers(s string) string {
	s = strings.TrimSpace(s)
	suffixes := []string{"(*)", "(c)", "(n)", "FAILED"}
	for {
		changed := false
		for _, suf := range suffixes {
			if strings.HasSuffix(s, suf) {
				s = strings.TrimSpace(strings.TrimSuffix(s, suf))
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return s
}

func gradleResolveCacheFilesDir(cacheDir string) string {
	clean := strings.TrimSpace(cacheDir)
	if clean == "" {
		return ""
	}
	clean = filepath.Clean(clean)
	nested := filepath.Join(clean, "caches", "modules-2", "files-2.1")
	if gradleDirExists(nested) {
		return nested
	}
	mid := filepath.Join(clean, "modules-2", "files-2.1")
	if gradleDirExists(mid) {
		return mid
	}
	return clean
}

func isValidGradleCoordPart(s string) bool {
	if !isValidMavenCoordPart(s) {
		return false
	}
	if strings.Contains(s, "..") || strings.ContainsRune(s, ':') {
		return false
	}
	return true
}

func gradleFindCachedArtifact(cacheFilesDir, group, artifact, version string) (localPath, sourcesPath string) {
	cacheFilesDir = strings.TrimSpace(cacheFilesDir)
	if cacheFilesDir == "" || !isValidGradleCoordPart(group) || !isValidGradleCoordPart(artifact) || !isValidGradleCoordPart(version) {
		return "", ""
	}
	cleanCache := filepath.Clean(cacheFilesDir)
	verDir := filepath.Clean(filepath.Join(cleanCache, group, artifact, version))
	if !isStrictlyWithinDir(cleanCache, verDir) {
		return "", ""
	}
	hashDirs, err := os.ReadDir(verDir)
	if err != nil {
		return "", ""
	}

	sort.Slice(hashDirs, func(i, j int) bool {
		return hashDirs[i].Name() < hashDirs[j].Name()
	})

	exactJar := artifact + "-" + version + ".jar"
	exactSources := artifact + "-" + version + "-sources.jar"
	var fallbackJar string

	for _, hd := range hashDirs {
		if !hd.IsDir() {
			continue
		}
		subDir := filepath.Clean(filepath.Join(verDir, hd.Name()))
		if !isStrictlyWithinDir(cleanCache, subDir) {
			continue
		}
		files, fErr := os.ReadDir(subDir)
		if fErr != nil {
			continue
		}
		sort.Slice(files, func(i, j int) bool {
			return files[i].Name() < files[j].Name()
		})
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			fname := f.Name()
			fullPath := filepath.Clean(filepath.Join(subDir, fname))
			if !isStrictlyWithinDir(cleanCache, fullPath) {
				continue
			}
			lower := strings.ToLower(fname)
			if fname == exactSources || (sourcesPath == "" && strings.HasSuffix(lower, "-sources.jar")) {
				sourcesPath = fullPath
				continue
			}
			if fname == exactJar {
				localPath = fullPath
				continue
			}
			if fallbackJar == "" && !strings.HasSuffix(lower, "-javadoc.jar") && !strings.HasSuffix(lower, "-tests.jar") && (strings.HasSuffix(lower, ".jar") || strings.HasSuffix(lower, ".aar")) {
				fallbackJar = fullPath
			}
		}
	}

	if localPath == "" {
		localPath = fallbackJar
	}
	return localPath, sourcesPath
}

// --- Pure-Go settings.gradle(.kts) & build.gradle(.kts) Parsers ---

type gradleSettingsInfo struct {
	RootProjectName string
	Includes        []string
	ProjectDirs     map[string]string
}

var (
	gradleRootNameRe   = regexp.MustCompile(`rootProject\.name\s*=\s*["']([^"']+)["']`)
	gradleProjectDirRe = regexp.MustCompile(`project\(\s*["']([^"']+)["']\s*\)\.projectDir\s*=\s*(?:file|File)\(\s*["']([^"']+)["']\s*\)`)
	gradleVersionRe    = regexp.MustCompile(`(?m)^\s*version\s*=?\s*["']([^"']+)["']`)
	gradleQuotedStrRe  = regexp.MustCompile(`["']([^"']+)["']`)
	gradleBuildDepRe   = regexp.MustCompile(`(?m)^\s*(implementation|api|runtimeOnly|compileOnly|testImplementation|testRuntimeOnly|testCompileOnly|annotationProcessor)\s*(?:\(\s*)?["']([^"'\s]+:[^"'\s]+(?::[^"'\s]+)?)["']`)
	gradleBuildMapRe   = regexp.MustCompile(`(?m)^\s*(implementation|api|runtimeOnly|compileOnly|testImplementation|testRuntimeOnly|testCompileOnly|annotationProcessor)\b([^\n]+)`)
)

func gradleParseSettings(content string) gradleSettingsInfo {
	stripped := gradleStripComments(content)
	info := gradleSettingsInfo{
		ProjectDirs: make(map[string]string),
	}
	if m := gradleRootNameRe.FindStringSubmatch(stripped); len(m) == 2 {
		info.RootProjectName = strings.TrimSpace(m[1])
	}
	for _, m := range gradleProjectDirRe.FindAllStringSubmatch(stripped, -1) {
		if len(m) == 3 {
			projKey := ":" + strings.TrimPrefix(strings.TrimSpace(m[1]), ":")
			info.ProjectDirs[projKey] = strings.TrimSpace(m[2])
		}
	}
	info.Includes = gradleExtractIncludes(stripped)
	return info
}

func gradleExtractIncludes(content string) []string {
	var out []string
	seen := make(map[string]bool)
	addProj := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		norm := ":" + strings.TrimPrefix(s, ":")
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}

	n := len(content)
	for i := 0; i < n; i++ {
		if !strings.HasPrefix(content[i:], "include") {
			continue
		}
		// Ensure word boundary before "include".
		if i > 0 && gradleIsIdentChar(content[i-1]) {
			continue
		}
		afterIdx := i + len("include")
		if afterIdx < n && gradleIsIdentChar(content[afterIdx]) {
			continue
		}
		j := afterIdx
		for j < n && (content[j] == ' ' || content[j] == '\t') {
			j++
		}
		if j >= n {
			break
		}

		// Kotlin/Groovy parenthesized form: include("a", "b") possibly spanning multiple lines.
		if content[j] == '(' {
			depth := 0
			start := j + 1
			inQuote := byte(0)
			for k := j; k < n; k++ {
				c := content[k]
				if inQuote != 0 {
					if c == '\\' && k+1 < n {
						k++
						continue
					}
					if c == inQuote {
						inQuote = 0
					}
					continue
				}
				if c == '"' || c == '\'' {
					inQuote = c
					continue
				}
				if c == '(' {
					depth++
				} else if c == ')' {
					depth--
					if depth == 0 {
						argChunk := content[start:k]
						for _, sm := range gradleQuotedStrRe.FindAllStringSubmatch(argChunk, -1) {
							addProj(sm[1])
						}
						i = k
						break
					}
				}
			}
			continue
		}

		// Groovy unparenthesized form: include 'a', ':b:c' until end of line.
		if content[j] == '"' || content[j] == '\'' {
			endLine := j
			for endLine < n && content[endLine] != '\n' && content[endLine] != ';' {
				endLine++
			}
			argChunk := content[j:endLine]
			for _, sm := range gradleQuotedStrRe.FindAllStringSubmatch(argChunk, -1) {
				addProj(sm[1])
			}
			i = endLine
		}
	}
	return out
}

func gradleIsIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.'
}

func gradleBuildSubprojectDescriptors(rootDir string, settings gradleSettingsInfo) []ModuleDescriptor {
	if len(settings.Includes) == 0 {
		return nil
	}
	var children []ModuleDescriptor
	seen := make(map[string]bool)
	for _, inc := range settings.Includes {
		relPath := strings.ReplaceAll(strings.TrimPrefix(inc, ":"), ":", string(filepath.Separator))
		if customDir, ok := settings.ProjectDirs[inc]; ok && customDir != "" {
			relPath = filepath.FromSlash(customDir)
		}
		subDir := filepath.Clean(filepath.Join(rootDir, relPath))
		key := canonicalPathKey(subDir)
		if seen[key] || !gradleDirExists(subDir) {
			continue
		}
		seen[key] = true

		subBuild := gradleFirstExisting(
			filepath.Join(subDir, "build.gradle.kts"),
			filepath.Join(subDir, "build.gradle"),
		)
		var subVer string
		if subBuild != "" {
			if data, err := os.ReadFile(subBuild); err == nil {
				subVer = gradleExtractProjectVersion(string(data))
			}
		} else {
			subBuild = filepath.Join(subDir, "build.gradle")
		}

		children = append(children, ModuleDescriptor{
			ProviderID:   gradleProviderID,
			DisplayName:  gradleProviderDisplayName,
			Name:         strings.TrimPrefix(inc, ":"),
			Version:      subVer,
			RootDir:      subDir,
			ManifestPath: subBuild,
		})
	}
	return children
}

func gradleExtractProjectVersion(buildContent string) string {
	stripped := gradleStripComments(buildContent)
	if m := gradleVersionRe.FindStringSubmatch(stripped); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func gradleParseBuildScriptDeps(content string, cacheDir string) []*DependencyNode {
	stripped := gradleStripComments(content)
	filesDir := gradleResolveCacheFilesDir(cacheDir)

	scopeOf := func(cfg string) string {
		switch cfg {
		case "testImplementation", "testRuntimeOnly", "testCompileOnly":
			return "test"
		case "runtimeOnly":
			return "runtime"
		case "compileOnly", "annotationProcessor":
			return "provided"
		default:
			return "compile"
		}
	}

	seen := make(map[string]*DependencyNode)
	addCoord := func(cfg, group, artifact, version string) {
		group = strings.TrimSpace(group)
		artifact = strings.TrimSpace(artifact)
		version = strings.TrimSpace(version)
		if group == "" || artifact == "" {
			return
		}
		id := group + ":" + artifact
		if _, exists := seen[id]; exists {
			return
		}
		localPath, sourcesPath := gradleFindCachedArtifact(filesDir, group, artifact, version)
		seen[id] = &DependencyNode{
			ID:          id,
			Group:       group,
			Name:        artifact,
			Version:     version,
			Direct:      true,
			Scope:       scopeOf(cfg),
			LocalPath:   localPath,
			SourcesPath: sourcesPath,
		}
	}

	// 1. String coordinate notation: implementation("g:a:v") or implementation 'g:a:v'
	for _, m := range gradleBuildDepRe.FindAllStringSubmatch(stripped, -1) {
		if len(m) < 3 {
			continue
		}
		parts := strings.Split(m[2], ":")
		if len(parts) < 2 {
			continue
		}
		ver := ""
		if len(parts) >= 3 {
			ver = parts[2]
		}
		addCoord(m[1], parts[0], parts[1], ver)
	}

	// 2. Named parameter notation: implementation(group = "g", name = "a", version = "v")
	//    or Groovy: implementation group: 'g', name: 'a', version: 'v'
	groupRe := regexp.MustCompile(`group\s*[:=]\s*["']([^"']+)["']`)
	nameRe := regexp.MustCompile(`name\s*[:=]\s*["']([^"']+)["']`)
	verRe := regexp.MustCompile(`version\s*[:=]\s*["']([^"']+)["']`)
	for _, m := range gradleBuildMapRe.FindAllStringSubmatch(stripped, -1) {
		if len(m) < 3 {
			continue
		}
		rest := m[2]
		gm := groupRe.FindStringSubmatch(rest)
		nm := nameRe.FindStringSubmatch(rest)
		if len(gm) < 2 || len(nm) < 2 {
			continue
		}
		ver := ""
		if vm := verRe.FindStringSubmatch(rest); len(vm) >= 2 {
			ver = vm[1]
		}
		addCoord(m[1], gm[1], nm[1], ver)
	}

	nodes := make([]*DependencyNode, 0, len(seen))
	for _, n := range seen {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Scope != nodes[j].Scope {
			return nodes[i].Scope < nodes[j].Scope
		}
		return nodes[i].ID < nodes[j].ID
	})
	return nodes
}

func gradleStripComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	inQuote := byte(0)
	for i := 0; i < n; i++ {
		c := s[i]
		if inQuote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < n {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			b.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '/' {
			for i < n && s[i] != '\n' {
				i++
			}
			if i < n {
				b.WriteByte('\n')
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				if s[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			i++
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func gradleDirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func (p *GradleProvider) runCommandOutput(ctx context.Context, workDir string, extraEnv map[string]string, bin string, args ...string) ([]byte, error) {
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

func (p *GradleProvider) runCommandStream(ctx context.Context, workDir string, extraEnv map[string]string, out io.Writer, bin string, args ...string) error {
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

func (p *GradleProvider) buildEnv(extra map[string]string) []string {
	var layers []map[string]string
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); len(overrides) > 0 {
			layers = append(layers, overrides)
		}
	}
	if p.GradleUserHome != "" {
		layers = append(layers, map[string]string{"GRADLE_USER_HOME": p.GradleUserHome})
	}
	if len(extra) > 0 {
		layers = append(layers, extra)
	}
	return mergeEnv(os.Environ(), layers...)
}
