package deps

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	mavenProviderID          = "maven"
	mavenProviderDisplayName = "Maven"
	mavenMaxModuleDepth      = 6
	mavenMaxWrapperWalkUp    = 8
	mavenMaxConfigBytes      = 64 << 10
	mavenMaxConfigArgs       = 128
	mavenMaxInterpDepth      = 8
	mavenDefaultGraphTimeout = 2 * time.Minute
	mavenEnvJavaHome         = "JAVA_HOME"
	mavenEnvSettingsPath     = "MAVEN_SETTINGS_PATH"
	mavenEnvRepoLocal        = "MAVEN_REPO_LOCAL"
)

var _ BuildProvider = (*MavenProvider)(nil)

// MavenProvider implements BuildProvider for Apache Maven projects (pom.xml, multi-module
// reactors, Maven Wrapper ./mvnw, custom settings.xml, and local .m2 repositories).
type MavenProvider struct {
	// EnvOverrides optionally supplies extra environment variables (such as JAVA_HOME,
	// MAVEN_SETTINGS_PATH, or MAVEN_REPO_LOCAL) merged on top of os.Environ().
	EnvOverrides func() map[string]string

	// MvnBin optionally overrides the fallback "mvn" executable name or path (used when
	// no project wrapper ./mvnw is found). Defaults to "mvn".
	MvnBin string

	// JavapBin optionally overrides the "javap" executable name or path. Defaults to "javap".
	JavapBin string
}

// NewMavenProvider constructs a MavenProvider with default toolchain binaries.
func NewMavenProvider() *MavenProvider {
	return &MavenProvider{}
}

// ID returns "maven".
func (p *MavenProvider) ID() string {
	return mavenProviderID
}

// DisplayName returns "Maven".
func (p *MavenProvider) DisplayName() string {
	return mavenProviderDisplayName
}

func (p *MavenProvider) fallbackMvnBin() string {
	if s := strings.TrimSpace(p.MvnBin); s != "" {
		return s
	}
	return "mvn"
}

func (p *MavenProvider) javapBin() string {
	if s := strings.TrimSpace(p.JavapBin); s != "" {
		return s
	}
	if javaHome := p.envValue(mavenEnvJavaHome, nil); javaHome != "" {
		name := "javap"
		if runtime.GOOS == "windows" {
			name = "javap.exe"
		}
		candidate := filepath.Join(javaHome, "bin", name)
		if fileExists(candidate) {
			return candidate
		}
	}
	return "javap"
}

// ---------------------------------------------------------------------------
// Wrapper, .mvn/maven.config, settings.xml, and local repository resolution
// ---------------------------------------------------------------------------

func mavenWrapperFilename(goos string) string {
	if goos == "windows" {
		return "mvnw.cmd"
	}
	return "mvnw"
}

// resolveMavenCommand locates the Maven executable (preferring ./mvnw or mvnw.cmd by
// walking up from rootDir to parent directories containing .mvn, falling back to p.MvnBin
// or "mvn") and collects extra safe arguments from .mvn/maven.config as well as configured
// MAVEN_SETTINGS_PATH (-s) and MAVEN_REPO_LOCAL (-Dmaven.repo.local=...).
func (p *MavenProvider) resolveMavenCommand(rootDir string) (bin string, extraConfigArgs []string) {
	bin, extraConfigArgs, _ = p.resolveMavenCommandWithEnv(rootDir, nil)
	return bin, extraConfigArgs
}

func (p *MavenProvider) resolveMavenCommandWithEnv(rootDir string, extraEnv map[string]string) (bin string, extraConfigArgs []string, isWrapper bool) {
	wrapperName := mavenWrapperFilename(runtime.GOOS)
	cleanRoot := strings.TrimSpace(rootDir)
	if cleanRoot != "" {
		cur := filepath.Clean(cleanRoot)
		for depth := 0; depth <= mavenMaxWrapperWalkUp && cur != "" && cur != "."; depth++ {
			wrapperPath := filepath.Join(cur, wrapperName)
			mvnDir := filepath.Join(cur, ".mvn")
			hasWrapper := fileExists(wrapperPath)
			hasMvnDir := dirExists(mvnDir)

			if hasWrapper && bin == "" {
				bin = wrapperPath
				isWrapper = true
			}
			if hasMvnDir {
				cfgPath := filepath.Join(mvnDir, "maven.config")
				if fileExists(cfgPath) && len(extraConfigArgs) == 0 {
					extraConfigArgs = readMavenConfigArgs(cfgPath)
				}
				break
			}
			if hasWrapper {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}

	if bin == "" {
		bin = p.fallbackMvnBin()
	}

	if settingsPath := p.configuredSettingsPath(extraEnv); settingsPath != "" {
		if isSafeMavenPathArg(settingsPath) {
			extraConfigArgs = append(extraConfigArgs, "-s", settingsPath)
		}
	}
	if repoLocal := p.configuredRepoLocal(extraEnv); repoLocal != "" {
		if isSafeMavenValue(repoLocal) {
			extraConfigArgs = append(extraConfigArgs, "-Dmaven.repo.local="+repoLocal)
		}
	}

	return bin, extraConfigArgs, isWrapper
}

func readMavenConfigArgs(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, mavenMaxConfigBytes))
	if err != nil {
		return nil
	}
	return parseMavenConfigArgs(string(data))
}

func parseMavenConfigArgs(raw string) []string {
	var args []string
	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		toks := splitMavenConfigLine(line)
		for _, tok := range toks {
			if tok == "" || !isSafeMavenValue(tok) {
				continue
			}
			args = append(args, tok)
			if len(args) >= mavenMaxConfigArgs {
				return args
			}
		}
	}
	return args
}

func splitMavenConfigLine(line string) []string {
	var toks []string
	var cur strings.Builder
	var quote byte
	inToken := false

	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case ' ', '\t', '\r', '\n':
			if inToken {
				toks = append(toks, cur.String())
				cur.Reset()
				inToken = false
			}
		case '"', '\'':
			quote = ch
			inToken = true
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}
	if inToken {
		toks = append(toks, cur.String())
	}
	return toks
}

func isSafeMavenValue(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func isSafeMavenPathArg(s string) bool {
	if !isSafeMavenValue(s) {
		return false
	}
	if strings.HasPrefix(s, "-") {
		return false
	}
	return true
}

func (p *MavenProvider) configuredSettingsPath(extraEnv map[string]string) string {
	v := p.envValue(mavenEnvSettingsPath, extraEnv)
	if v == "" {
		return ""
	}
	return expandHomePath(v)
}

func (p *MavenProvider) configuredRepoLocal(extraEnv map[string]string) string {
	v := p.envValue(mavenEnvRepoLocal, extraEnv)
	if v == "" {
		return ""
	}
	return expandHomePath(v)
}

func (p *MavenProvider) resolveSettingsPath(extraEnv map[string]string) string {
	if configured := p.configuredSettingsPath(extraEnv); configured != "" {
		return filepath.Clean(configured)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	defaultSettings := filepath.Join(home, ".m2", "settings.xml")
	if fileExists(defaultSettings) {
		return defaultSettings
	}
	return ""
}

func (p *MavenProvider) resolveLocalRepo(extraEnv map[string]string) string {
	if configured := p.configuredRepoLocal(extraEnv); configured != "" {
		return filepath.Clean(configured)
	}

	home, _ := os.UserHomeDir()

	settingsPath := p.configuredSettingsPath(extraEnv)
	if settingsPath == "" && strings.TrimSpace(home) != "" {
		settingsPath = filepath.Join(home, ".m2", "settings.xml")
	}
	if settingsPath != "" && fileExists(settingsPath) {
		if repo, err := parseMavenSettingsLocalRepo(settingsPath, home); err == nil && repo != "" {
			return filepath.Clean(repo)
		}
	}

	if strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".m2", "repository")
	}
	return ""
}

type xmlMavenSettings struct {
	XMLName         xml.Name `xml:"settings"`
	LocalRepository string   `xml:"localRepository"`
}

func parseMavenSettingsLocalRepo(settingsPath, homeDir string) (string, error) {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return "", err
	}
	return parseMavenSettingsLocalRepoBytes(data, homeDir)
}

func parseMavenSettingsLocalRepoBytes(data []byte, homeDir string) (string, error) {
	var s xmlMavenSettings
	if err := decodeMavenXML(bytes.NewReader(data), &s); err != nil {
		return "", err
	}
	repo := strings.TrimSpace(s.LocalRepository)
	if repo == "" {
		return "", nil
	}
	repo = expandMavenSettingsPlaceholders(repo, homeDir)
	repo = expandHomePath(repo)
	return filepath.Clean(repo), nil
}

func expandMavenSettingsPlaceholders(s, homeDir string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		start := strings.Index(s[i:], "${")
		if start < 0 {
			out.WriteString(s[i:])
			break
		}
		out.WriteString(s[i : i+start])
		exprStart := i + start + 2
		end := strings.IndexByte(s[exprStart:], '}')
		if end < 0 {
			out.WriteString(s[i+start:])
			break
		}
		key := strings.TrimSpace(s[exprStart : exprStart+end])
		switch {
		case key == "user.home" && homeDir != "":
			out.WriteString(homeDir)
		case strings.HasPrefix(key, "env."):
			envKey := strings.TrimPrefix(key, "env.")
			if v, ok := os.LookupEnv(envKey); ok {
				out.WriteString(v)
			} else {
				out.WriteString(s[i+start : exprStart+end+1])
			}
		default:
			out.WriteString(s[i+start : exprStart+end+1])
		}
		i = exprStart + end + 1
	}
	return out.String()
}

func expandHomePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// ---------------------------------------------------------------------------
// Pure-Go pom.xml XML parsing, parent inheritance & property interpolation
// ---------------------------------------------------------------------------

type mavenProperties map[string]string

func (m *mavenProperties) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	if *m == nil {
		*m = make(map[string]string)
	}
	for {
		tok, err := d.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var val string
			if err := d.DecodeElement(&val, &t); err != nil {
				return err
			}
			(*m)[t.Name.Local] = strings.TrimSpace(val)
		case xml.EndElement:
			if t.Name == start.Name {
				return nil
			}
		}
	}
}

type xmlMavenParent struct {
	GroupID      string  `xml:"groupId"`
	ArtifactID   string  `xml:"artifactId"`
	Version      string  `xml:"version"`
	RelativePath *string `xml:"relativePath"`
}

type xmlMavenDependency struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
	Type       string `xml:"type"`
	Classifier string `xml:"classifier"`
	Scope      string `xml:"scope"`
	Optional   string `xml:"optional"`
}

type xmlMavenProfile struct {
	ID string `xml:"id"`
}

type xmlMavenProject struct {
	XMLName      xml.Name             `xml:"project"`
	Parent       *xmlMavenParent      `xml:"parent"`
	GroupID      string               `xml:"groupId"`
	ArtifactID   string               `xml:"artifactId"`
	Version      string               `xml:"version"`
	Packaging    string               `xml:"packaging"`
	Modules      []string             `xml:"modules>module"`
	Profiles     []xmlMavenProfile    `xml:"profiles>profile"`
	Properties   mavenProperties      `xml:"properties"`
	DepMgmt      []xmlMavenDependency `xml:"dependencyManagement>dependencies>dependency"`
	Dependencies []xmlMavenDependency `xml:"dependencies>dependency"`
}

type effectiveMavenPOM struct {
	GroupID      string
	ArtifactID   string
	Version      string
	Packaging    string
	Modules      []string
	Profiles     []string
	Properties   map[string]string
	ManagedDeps  map[string]xmlMavenDependency // key: groupId:artifactId
	Dependencies []resolvedMavenDep
}

type resolvedMavenDep struct {
	GroupID    string
	ArtifactID string
	Version    string
	Type       string
	Classifier string
	Scope      string
}

func decodeMavenXML(r io.Reader, dst any) error {
	dec := xml.NewDecoder(r)
	dec.CharsetReader = mavenCharsetReader
	return dec.Decode(dst)
}

func mavenCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "windows-1252":
		return &latin1Reader{r: input}, nil
	default:
		return nil, fmt.Errorf("deps: unsupported XML charset %q", charset)
	}
}

type latin1Reader struct {
	r   io.Reader
	buf []byte
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(l.buf) > 0 {
		n := copy(p, l.buf)
		l.buf = l.buf[n:]
		return n, nil
	}
	raw := make([]byte, len(p))
	n, err := l.r.Read(raw)
	if n > 0 {
		var out bytes.Buffer
		out.Grow(n * 2)
		for _, b := range raw[:n] {
			out.WriteRune(rune(b))
		}
		converted := out.Bytes()
		copied := copy(p, converted)
		if copied < len(converted) {
			l.buf = append(l.buf[:0], converted[copied:]...)
			if errors.Is(err, io.EOF) {
				err = nil
			}
		}
		return copied, err
	}
	return 0, err
}

func parsePOMFile(path string) (*xmlMavenProject, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var proj xmlMavenProject
	if err := decodeMavenXML(bytes.NewReader(data), &proj); err != nil {
		return nil, err
	}
	return &proj, nil
}

func loadEffectivePOM(pomPath string, inherited *effectiveMavenPOM, depth int, visited map[string]bool) (*effectiveMavenPOM, error) {
	cleanPath := filepath.Clean(pomPath)
	key := canonicalPathKey(cleanPath)
	if visited == nil {
		visited = make(map[string]bool)
	}
	if visited[key] {
		return nil, fmt.Errorf("deps: cyclic parent POM reference at %s", cleanPath)
	}
	visited[key] = true
	defer delete(visited, key)

	proj, err := parsePOMFile(cleanPath)
	if err != nil {
		return nil, err
	}

	var parentEff *effectiveMavenPOM
	if proj.Parent != nil {
		parentGroup := strings.TrimSpace(proj.Parent.GroupID)
		parentArtifact := strings.TrimSpace(proj.Parent.ArtifactID)
		matchesParent := func(cand *effectiveMavenPOM) bool {
			if cand == nil {
				return false
			}
			if parentGroup != "" && cand.GroupID != "" && cand.GroupID != parentGroup {
				return false
			}
			if parentArtifact != "" && cand.ArtifactID != "" && cand.ArtifactID != parentArtifact {
				return false
			}
			return true
		}
		if matchesParent(inherited) {
			parentEff = inherited
		} else if depth < mavenMaxModuleDepth {
			if parentPomPath, ok := resolveLocalParentPOMPath(filepath.Dir(cleanPath), proj.Parent); ok {
				if candidate, pErr := loadEffectivePOM(parentPomPath, nil, depth+1, visited); pErr == nil && matchesParent(candidate) {
					parentEff = candidate
				}
			}
		}
	}

	props := make(map[string]string)
	if parentEff != nil {
		for k, v := range parentEff.Properties {
			props[k] = v
		}
	}
	for k, v := range proj.Properties {
		props[k] = v
	}

	groupID := strings.TrimSpace(proj.GroupID)
	if groupID == "" && proj.Parent != nil {
		groupID = strings.TrimSpace(proj.Parent.GroupID)
	}
	if groupID == "" && parentEff != nil {
		groupID = parentEff.GroupID
	}

	artifactID := strings.TrimSpace(proj.ArtifactID)

	version := strings.TrimSpace(proj.Version)
	if version == "" && proj.Parent != nil {
		version = strings.TrimSpace(proj.Parent.Version)
	}
	if version == "" && parentEff != nil {
		version = parentEff.Version
	}

	parentGroupID := ""
	parentArtifactID := ""
	parentVersion := ""
	if proj.Parent != nil {
		parentGroupID = strings.TrimSpace(proj.Parent.GroupID)
		parentArtifactID = strings.TrimSpace(proj.Parent.ArtifactID)
		parentVersion = strings.TrimSpace(proj.Parent.Version)
	}
	if parentGroupID == "" && parentEff != nil {
		parentGroupID = parentEff.GroupID
	}
	if parentArtifactID == "" && parentEff != nil {
		parentArtifactID = parentEff.ArtifactID
	}
	if parentVersion == "" && parentEff != nil {
		parentVersion = parentEff.Version
	}

	// Build interpolation lookup table (user properties + Maven built-in project/parent properties).
	lookup := make(map[string]string, len(props)+10)
	for k, v := range props {
		lookup[k] = v
	}
	setBuiltin := func(k, v string) {
		if v != "" {
			lookup[k] = v
		}
	}
	setBuiltin("project.basedir", filepath.Dir(cleanPath))
	setBuiltin("project.parent.groupId", parentGroupID)
	setBuiltin("project.parent.artifactId", parentArtifactID)
	setBuiltin("project.parent.version", parentVersion)
	setBuiltin("project.groupId", groupID)
	setBuiltin("pom.groupId", groupID)
	setBuiltin("project.artifactId", artifactID)
	setBuiltin("pom.artifactId", artifactID)
	setBuiltin("project.version", version)
	setBuiltin("pom.version", version)

	// Interpolate core coordinates (handles CI-friendly versions such as ${revision}).
	groupID = interpolateMavenProps(groupID, lookup)
	artifactID = interpolateMavenProps(artifactID, lookup)
	version = interpolateMavenProps(version, lookup)
	setBuiltin("project.groupId", groupID)
	setBuiltin("pom.groupId", groupID)
	setBuiltin("project.artifactId", artifactID)
	setBuiltin("pom.artifactId", artifactID)
	setBuiltin("project.version", version)
	setBuiltin("pom.version", version)

	// Merge dependencyManagement from parent and current POM.
	managed := make(map[string]xmlMavenDependency)
	if parentEff != nil {
		for k, v := range parentEff.ManagedDeps {
			managed[k] = v
		}
	}
	for _, d := range proj.DepMgmt {
		g := interpolateMavenProps(strings.TrimSpace(d.GroupID), lookup)
		a := interpolateMavenProps(strings.TrimSpace(d.ArtifactID), lookup)
		if g == "" || a == "" {
			continue
		}
		managed[g+":"+a] = xmlMavenDependency{
			GroupID:    g,
			ArtifactID: a,
			Version:    interpolateMavenProps(strings.TrimSpace(d.Version), lookup),
			Type:       interpolateMavenProps(strings.TrimSpace(d.Type), lookup),
			Classifier: interpolateMavenProps(strings.TrimSpace(d.Classifier), lookup),
			Scope:      interpolateMavenProps(strings.TrimSpace(d.Scope), lookup),
		}
	}

	// Resolve direct dependencies.
	deps := make([]resolvedMavenDep, 0, len(proj.Dependencies))
	for _, d := range proj.Dependencies {
		g := interpolateMavenProps(strings.TrimSpace(d.GroupID), lookup)
		a := interpolateMavenProps(strings.TrimSpace(d.ArtifactID), lookup)
		if g == "" || a == "" {
			continue
		}
		ver := interpolateMavenProps(strings.TrimSpace(d.Version), lookup)
		typ := interpolateMavenProps(strings.TrimSpace(d.Type), lookup)
		cls := interpolateMavenProps(strings.TrimSpace(d.Classifier), lookup)
		scope := interpolateMavenProps(strings.TrimSpace(d.Scope), lookup)

		if mgmt, ok := managed[g+":"+a]; ok {
			if ver == "" {
				ver = mgmt.Version
			}
			if scope == "" {
				scope = mgmt.Scope
			}
			if typ == "" {
				typ = mgmt.Type
			}
			if cls == "" {
				cls = mgmt.Classifier
			}
		}
		if typ == "" {
			typ = "jar"
		}
		if scope == "" {
			scope = "compile"
		}
		deps = append(deps, resolvedMavenDep{
			GroupID:    g,
			ArtifactID: a,
			Version:    ver,
			Type:       typ,
			Classifier: cls,
			Scope:      scope,
		})
	}

	// Deduplicate profiles preserving declaration order.
	var profiles []string
	seenProf := make(map[string]struct{}, len(proj.Profiles))
	for _, prof := range proj.Profiles {
		id := strings.TrimSpace(prof.ID)
		if id == "" {
			continue
		}
		if _, dup := seenProf[id]; dup {
			continue
		}
		seenProf[id] = struct{}{}
		profiles = append(profiles, id)
	}

	// Clean module entries.
	var modules []string
	for _, m := range proj.Modules {
		m = strings.TrimSpace(m)
		if m != "" {
			modules = append(modules, m)
		}
	}

	return &effectiveMavenPOM{
		GroupID:      groupID,
		ArtifactID:   artifactID,
		Version:      version,
		Packaging:    strings.TrimSpace(proj.Packaging),
		Modules:      modules,
		Profiles:     profiles,
		Properties:   props,
		ManagedDeps:  managed,
		Dependencies: deps,
	}, nil
}

func resolveLocalParentPOMPath(dir string, parent *xmlMavenParent) (string, bool) {
	if parent == nil {
		return "", false
	}
	rel := "../pom.xml"
	if parent.RelativePath != nil {
		rel = strings.TrimSpace(*parent.RelativePath)
		if rel == "" {
			return "", false
		}
	}
	target := rel
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	target = filepath.Clean(target)
	if dirExists(target) {
		target = filepath.Join(target, "pom.xml")
	}
	if !fileExists(target) {
		return "", false
	}
	return target, true
}

func interpolateMavenProps(val string, props map[string]string) string {
	if !strings.Contains(val, "${") || len(props) == 0 {
		return val
	}
	cur := val
	for iter := 0; iter < mavenMaxInterpDepth; iter++ {
		if !strings.Contains(cur, "${") {
			break
		}
		changed := false
		var out strings.Builder
		i := 0
		for i < len(cur) {
			start := strings.Index(cur[i:], "${")
			if start < 0 {
				out.WriteString(cur[i:])
				break
			}
			out.WriteString(cur[i : i+start])
			keyStart := i + start + 2
			end := strings.IndexByte(cur[keyStart:], '}')
			if end < 0 {
				out.WriteString(cur[i+start:])
				break
			}
			key := strings.TrimSpace(cur[keyStart : keyStart+end])
			placeholder := cur[i+start : keyStart+end+1]
			if repl, ok := props[key]; ok && repl != "" && repl != placeholder {
				out.WriteString(repl)
				changed = true
			} else {
				out.WriteString(placeholder)
			}
			i = keyStart + end + 1
		}
		next := out.String()
		if !changed || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// ---------------------------------------------------------------------------
// Detect
// ---------------------------------------------------------------------------

// Detect inspects root using a fast pure-Go XML scan (no subprocesses) for a root pom.xml
// (recursively parsing <modules> into Children with cycle guard and max depth 6) or
// immediate first-level subdirectories containing pom.xml.
func (p *MavenProvider) Detect(root string) ([]ModuleDescriptor, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, false
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	rootPom := filepath.Join(cleanRoot, "pom.xml")
	if fileExists(rootPom) {
		mod, err := detectMavenModuleTree(cleanRoot, rootPom, nil, 0, make(map[string]bool))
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
		subPom := filepath.Join(subDir, "pom.xml")
		if !fileExists(subPom) {
			continue
		}
		mod, err := detectMavenModuleTree(subDir, subPom, nil, 0, make(map[string]bool))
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

func detectMavenModuleTree(dir, pomPath string, parentEff *effectiveMavenPOM, depth int, ancestors map[string]bool) (ModuleDescriptor, error) {
	cleanDir := filepath.Clean(dir)
	cleanPom := filepath.Clean(pomPath)
	key := canonicalPathKey(cleanPom)
	if ancestors[key] {
		return ModuleDescriptor{}, fmt.Errorf("deps: maven module cycle at %s", cleanPom)
	}
	ancestors[key] = true
	defer delete(ancestors, key)

	eff, err := loadEffectivePOM(cleanPom, parentEff, depth, nil)
	if err != nil {
		return ModuleDescriptor{}, err
	}

	name := eff.ArtifactID
	if name == "" {
		name = filepath.Base(cleanDir)
	}

	var children []ModuleDescriptor
	if depth < mavenMaxModuleDepth && len(eff.Modules) > 0 {
		seenChild := make(map[string]struct{}, len(eff.Modules))
		for _, rawMod := range eff.Modules {
			childDir, childPom, ok := resolveMavenChildModulePath(cleanDir, rawMod)
			if !ok {
				continue
			}
			childKey := canonicalPathKey(childPom)
			if _, dup := seenChild[childKey]; dup {
				continue
			}
			if ancestors[childKey] {
				continue
			}
			seenChild[childKey] = struct{}{}

			childDesc, childErr := detectMavenModuleTree(childDir, childPom, eff, depth+1, ancestors)
			if childErr != nil {
				continue
			}
			children = append(children, childDesc)
		}
	}

	return ModuleDescriptor{
		ProviderID:   mavenProviderID,
		DisplayName:  mavenProviderDisplayName,
		Name:         name,
		Version:      eff.Version,
		RootDir:      cleanDir,
		ManifestPath: cleanPom,
		Children:     children,
		Profiles:     eff.Profiles,
	}, nil
}

func resolveMavenChildModulePath(parentDir, rawMod string) (childDir, childPom string, ok bool) {
	modPath := strings.TrimSpace(rawMod)
	if modPath == "" {
		return "", "", false
	}
	if !filepath.IsAbs(modPath) {
		modPath = filepath.Join(parentDir, modPath)
	}
	modPath = filepath.Clean(modPath)
	if strings.HasSuffix(strings.ToLower(modPath), ".xml") && fileExists(modPath) {
		return filepath.Dir(modPath), modPath, true
	}
	pom := filepath.Join(modPath, "pom.xml")
	if !fileExists(pom) {
		return "", "", false
	}
	return modPath, pom, true
}

// ---------------------------------------------------------------------------
// LoadGraph & ParseMavenDependencyTree
// ---------------------------------------------------------------------------

// LoadGraph resolves the Maven toolchain environment and dependency tree for mod.
// It runs `<mvn> dependency:tree -DoutputType=text -B`, and gracefully falls back to
// pure-Go pom.xml parsing + local repository mapping when Maven is unavailable or fails.
func (p *MavenProvider) LoadGraph(ctx context.Context, mod ModuleDescriptor) (*DependencyGraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: maven module root directory is empty")
	}

	bin, extraConfigArgs, isWrapper := p.resolveMavenCommandWithEnv(workDir, nil)
	settingsPath := p.resolveSettingsPath(nil)
	localRepo := p.resolveLocalRepo(nil)
	javaHome := p.envValue(mavenEnvJavaHome, nil)

	vars := make(map[string]string)
	if settingsPath != "" {
		vars["settings"] = settingsPath
	}
	if isWrapper {
		vars["wrapper"] = bin
	}

	cmdCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		cmdCtx, cancel = context.WithTimeout(ctx, mavenDefaultGraphTimeout)
		defer cancel()
	}

	args := buildMavenCommandArgs(extraConfigArgs, "dependency:tree", "-DoutputType=text", "-B")
	out, cmdErr := p.runCommandOutput(cmdCtx, workDir, nil, bin, args...)

	var nodes []*DependencyNode
	if cmdErr == nil {
		nodes = ParseMavenDependencyTree(string(out), localRepo)
	} else {
		// Respect explicit caller cancellation.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Graceful fallback to pure-Go pom.xml parsing.
		pomPath := strings.TrimSpace(mod.ManifestPath)
		if pomPath == "" {
			pomPath = filepath.Join(workDir, "pom.xml")
		}
		fallbackNodes, pomErr := loadPOMFallbackNodes(pomPath, localRepo)
		if pomErr != nil {
			return nil, fmt.Errorf("deps: maven dependency:tree failed (%w) and pom.xml fallback failed: %v", cmdErr, pomErr)
		}
		nodes = fallbackNodes
		vars["fallback"] = "pom.xml"
	}

	resolvedMod := mod
	if resolvedMod.ProviderID == "" {
		resolvedMod.ProviderID = mavenProviderID
	}
	if resolvedMod.DisplayName == "" {
		resolvedMod.DisplayName = mavenProviderDisplayName
	}

	return &DependencyGraph{
		ProviderID: mavenProviderID,
		Module:     resolvedMod,
		LoadedAt:   time.Now().UTC(),
		FromCache:  false,
		Env: ToolchainEnv{
			Tool:     "maven",
			Home:     javaHome,
			CacheDir: localRepo,
			Vars:     vars,
		},
		Nodes: nodes,
	}, nil
}

func loadPOMFallbackNodes(pomPath, localRepo string) ([]*DependencyNode, error) {
	eff, err := loadEffectivePOM(pomPath, nil, 0, nil)
	if err != nil {
		return nil, err
	}
	nodes := make([]*DependencyNode, 0, len(eff.Dependencies))
	for _, d := range eff.Dependencies {
		localPath, sourcesPath := mavenArtifactPaths(localRepo, d.GroupID, d.ArtifactID, d.Version, d.Classifier)
		nodes = append(nodes, &DependencyNode{
			ID:          d.GroupID + ":" + d.ArtifactID,
			Group:       d.GroupID,
			Name:        d.ArtifactID,
			Version:     d.Version,
			Direct:      true,
			Scope:       d.Scope,
			LocalPath:   localPath,
			SourcesPath: sourcesPath,
		})
	}
	return nodes, nil
}

// ParseMavenDependencyTree parses the text output of `mvn dependency:tree -DoutputType=text -B`
// into a hierarchical slice of direct DependencyNode roots with transitive Children.
//
// It handles optional "[INFO] " prefixes, root project lines, tree indentation tokens
// ("+- ", "\- ", "|  ", "   "), 4-part (group:artifact:type:version), 5-part
// (group:artifact:type:version:scope), and 6-part (group:artifact:type:classifier:version:scope)
// coordinates. Depth-1 dependencies are marked Direct=true, LocalPath points into localRepo,
// and SourcesPath is populated when the corresponding -sources.jar exists on disk.
func ParseMavenDependencyTree(raw, localRepo string) []*DependencyNode {
	type mavenNodeKey struct {
		id         string
		version    string
		scope      string
		classifier string
	}

	var roots []*DependencyNode
	stack := make(map[int]*DependencyNode)
	rootByKey := make(map[mavenNodeKey]*DependencyNode)
	childByKey := make(map[*DependencyNode]map[mavenNodeKey]*DependencyNode)

	clearStackFrom := func(minDepth int) {
		for d := range stack {
			if d >= minDepth {
				delete(stack, d)
			}
		}
	}

	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		line = stripMavenLogInfoPrefix(line)
		if line == "" {
			continue
		}

		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "---") {
			clearStackFrom(1)
			continue
		}

		depth, coordToken, isBranch := parseMavenTreeBranch(line)
		if !isBranch {
			// A root project coordinate line (no branch prefix) starts a new reactor module section.
			if _, ok := parseMavenCoordinate(firstWhitespaceToken(trimmed)); ok {
				clearStackFrom(1)
			}
			continue
		}

		coord, ok := parseMavenCoordinate(coordToken)
		if !ok {
			continue
		}

		localPath, sourcesPath := mavenArtifactPaths(localRepo, coord.group, coord.artifact, coord.version, coord.classifier)
		node := &DependencyNode{
			ID:          coord.group + ":" + coord.artifact,
			Group:       coord.group,
			Name:        coord.artifact,
			Version:     coord.version,
			Direct:      depth == 1,
			Scope:       coord.scope,
			LocalPath:   localPath,
			SourcesPath: sourcesPath,
		}
		key := mavenNodeKey{
			id:         node.ID,
			version:    node.Version,
			scope:      node.Scope,
			classifier: coord.classifier,
		}

		if depth <= 1 {
			if existing, dup := rootByKey[key]; dup {
				stack[1] = existing
				clearStackFrom(2)
				continue
			}
			rootByKey[key] = node
			roots = append(roots, node)
			stack[1] = node
			clearStackFrom(2)
			continue
		}

		// Attach to nearest available ancestor (normally depth-1).
		var parent *DependencyNode
		for pd := depth - 1; pd >= 1; pd-- {
			if pNode, exists := stack[pd]; exists {
				parent = pNode
				break
			}
		}
		if parent != nil {
			childrenMap := childByKey[parent]
			if childrenMap == nil {
				childrenMap = make(map[mavenNodeKey]*DependencyNode)
				childByKey[parent] = childrenMap
			}
			if existing, dup := childrenMap[key]; dup {
				stack[depth] = existing
				clearStackFrom(depth + 1)
				continue
			}
			childrenMap[key] = node
			parent.Children = append(parent.Children, node)
		} else {
			if existing, dup := rootByKey[key]; dup {
				stack[depth] = existing
				clearStackFrom(depth + 1)
				continue
			}
			rootByKey[key] = node
			roots = append(roots, node)
		}
		stack[depth] = node
		clearStackFrom(depth + 1)
	}

	return roots
}

func stripMavenLogInfoPrefix(line string) string {
	if strings.HasPrefix(line, "[INFO] ") {
		return line[len("[INFO] "):]
	}
	if line == "[INFO]" {
		return ""
	}
	return line
}

func parseMavenTreeBranch(line string) (depth int, coordToken string, ok bool) {
	rest := line
	depth = 0
	for len(rest) >= 3 {
		prefix := rest[:3]
		switch prefix {
		case "|  ", "   ":
			depth++
			rest = rest[3:]
		case "+- ", `\- `:
			depth++
			rest = rest[3:]
			tok := firstWhitespaceToken(strings.TrimSpace(rest))
			if tok == "" {
				return 0, "", false
			}
			return depth, tok, true
		default:
			return 0, "", false
		}
	}
	return 0, "", false
}

func firstWhitespaceToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		return s[:idx]
	}
	return s
}

type parsedMavenCoord struct {
	group      string
	artifact   string
	packaging  string
	classifier string
	version    string
	scope      string
}

func parseMavenCoordinate(tok string) (parsedMavenCoord, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return parsedMavenCoord{}, false
	}
	// Strip surrounding parentheses that Maven uses in verbose omitted lines, e.g. "(g:a:jar:v:compile".
	tok = strings.TrimLeft(tok, "(")
	tok = strings.TrimRight(tok, ")")

	parts := strings.Split(tok, ":")
	var c parsedMavenCoord
	switch len(parts) {
	case 4:
		// group:artifact:type:version
		c = parsedMavenCoord{
			group:     parts[0],
			artifact:  parts[1],
			packaging: parts[2],
			version:   parts[3],
			scope:     "compile",
		}
	case 5:
		// group:artifact:type:version:scope
		c = parsedMavenCoord{
			group:     parts[0],
			artifact:  parts[1],
			packaging: parts[2],
			version:   parts[3],
			scope:     parts[4],
		}
	case 6:
		// group:artifact:type:classifier:version:scope
		c = parsedMavenCoord{
			group:      parts[0],
			artifact:   parts[1],
			packaging:  parts[2],
			classifier: parts[3],
			version:    parts[4],
			scope:      parts[5],
		}
	default:
		return parsedMavenCoord{}, false
	}

	if !isValidMavenCoordPart(c.group) || !isValidMavenCoordPart(c.artifact) || !isValidMavenCoordPart(c.version) {
		return parsedMavenCoord{}, false
	}
	if c.scope == "" {
		c.scope = "compile"
	}
	return c, true
}

func isValidMavenCoordPart(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, `/\`) {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func mavenArtifactPaths(localRepo, group, artifact, version, classifier string) (localPath, sourcesPath string) {
	localRepo = strings.TrimSpace(localRepo)
	if localRepo == "" || !isValidMavenCoordPart(group) || !isValidMavenCoordPart(artifact) || !isValidMavenCoordPart(version) {
		return "", ""
	}
	// Guard against traversal segments inside groupId.
	groupParts := strings.Split(group, ".")
	for _, seg := range groupParts {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) {
			return "", ""
		}
	}

	pathElems := make([]string, 0, len(groupParts)+3)
	pathElems = append(pathElems, filepath.Clean(localRepo))
	pathElems = append(pathElems, groupParts...)
	pathElems = append(pathElems, artifact, version)
	artifactDir := filepath.Join(pathElems...)

	baseJar := filepath.Join(artifactDir, artifact+"-"+version+".jar")
	localPath = baseJar
	if classifier != "" && isValidMavenCoordPart(classifier) {
		classifiedJar := filepath.Join(artifactDir, artifact+"-"+version+"-"+classifier+".jar")
		if fileExists(classifiedJar) {
			localPath = classifiedJar
		}
	}

	sourcesCandidate := filepath.Join(artifactDir, artifact+"-"+version+"-sources.jar")
	if fileExists(sourcesCandidate) {
		sourcesPath = sourcesCandidate
	}
	return localPath, sourcesPath
}

// ---------------------------------------------------------------------------
// ExternalLibraries
// ---------------------------------------------------------------------------

// ExternalLibraries collects unique resolved Maven artifacts for mod, preferring
// -sources.jar archives when present on disk and falling back to binary .jar archives,
// wrapped in a read-only "Maven Libraries (N)" root entry.
func (p *MavenProvider) ExternalLibraries(ctx context.Context, mod ModuleDescriptor) ([]ExternalLibRoot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		return nil, err
	}

	localRepo := graph.Env.CacheDir
	if localRepo == "" {
		localRepo = p.resolveLocalRepo(nil)
	}

	seen := make(map[string]struct{})
	var subs []ExternalLibRoot

	addNode := func(n *DependencyNode) {
		if n == nil {
			return
		}
		g := strings.TrimSpace(n.Group)
		a := strings.TrimSpace(n.Name)
		if g == "" && strings.Contains(n.ID, ":") {
			g, a, _ = strings.Cut(n.ID, ":")
		}
		v := strings.TrimSpace(n.Version)
		if g == "" || a == "" || v == "" {
			return
		}

		var kindPath, label string
		if n.SourcesPath != "" && fileExists(n.SourcesPath) {
			kindPath = n.SourcesPath
			label = fmt.Sprintf("%s:%s:%s (sources)", g, a, v)
		} else if n.LocalPath != "" && fileExists(n.LocalPath) {
			kindPath = n.LocalPath
			label = fmt.Sprintf("%s:%s:%s", g, a, v)
		} else {
			return
		}

		key := g + "\x00" + a + "\x00" + v + "\x00" + canonicalPathKey(kindPath)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}

		subs = append(subs, ExternalLibRoot{
			ProviderID: mavenProviderID,
			Group:      "Maven",
			Label:      label,
			Kind:       "zip",
			Path:       kindPath,
			ReadOnly:   true,
		})
	}

	visitedNodes := make(map[*DependencyNode]bool)
	var walkNodes func(nodes []*DependencyNode)
	walkNodes = func(nodes []*DependencyNode) {
		for _, n := range nodes {
			if n == nil || visitedNodes[n] {
				continue
			}
			visitedNodes[n] = true
			addNode(n)
			if len(n.Children) > 0 {
				walkNodes(n.Children)
			}
		}
	}
	walkNodes(graph.Nodes)

	// In offline pom.xml fallback mode on multi-module aggregator roots, also gather
	// dependencies declared in child module POMs so External Libraries stay populated.
	if graph.Env.Vars["fallback"] == "pom.xml" && len(mod.Children) > 0 {
		var walkChildren func(children []ModuleDescriptor)
		walkChildren = func(children []ModuleDescriptor) {
			for _, child := range children {
				pomPath := strings.TrimSpace(child.ManifestPath)
				if pomPath == "" && child.RootDir != "" {
					pomPath = filepath.Join(child.RootDir, "pom.xml")
				}
				if pomPath != "" {
					if childNodes, cErr := loadPOMFallbackNodes(pomPath, localRepo); cErr == nil {
						walkNodes(childNodes)
					}
				}
				if len(child.Children) > 0 {
					walkChildren(child.Children)
				}
			}
		}
		walkChildren(mod.Children)
	}

	sort.Slice(subs, func(i, j int) bool {
		return subs[i].Label < subs[j].Label
	})

	if len(subs) == 0 && localRepo == "" {
		return nil, nil
	}

	return []ExternalLibRoot{
		{
			ProviderID: mavenProviderID,
			Group:      "Maven",
			Label:      fmt.Sprintf("Maven Libraries (%d)", len(subs)),
			Kind:       "dir",
			Path:       localRepo,
			ReadOnly:   true,
			SubItems:   subs,
		},
	}, nil
}

// ---------------------------------------------------------------------------
// Class Skeleton Fallback (javap)
// ---------------------------------------------------------------------------

// InspectClassSkeleton runs `javap -p -cp <jarPath> <className>` using the provider's
// configured JavapBin (or JAVA_HOME/bin/javap, falling back to "javap").
func (p *MavenProvider) InspectClassSkeleton(ctx context.Context, jarPath, className string) (string, error) {
	return InspectClassSkeleton(ctx, p.javapBin(), jarPath, className)
}

// InspectClassSkeleton runs `javap -p -cp <jarPath> <className>` to render a class
// member skeleton for classes inside binary JARs when -sources.jar is not downloaded.
// All inputs are validated to prevent CLI flag injection.
func InspectClassSkeleton(ctx context.Context, javapBin, jarPath, className string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	bin := strings.TrimSpace(javapBin)
	if bin == "" {
		bin = "javap"
	} else if !isSafeMavenPathArg(bin) {
		return "", fmt.Errorf("deps: invalid javap executable %q", javapBin)
	}

	jarPath = strings.TrimSpace(jarPath)
	if !isSafeMavenPathArg(jarPath) {
		return "", fmt.Errorf("deps: invalid jar path %q", jarPath)
	}

	className = strings.TrimSpace(className)
	if err := validateJavaClassName(className); err != nil {
		return "", err
	}

	cmd := exec.CommandContext(ctx, bin, "-p", "-cp", jarPath, className)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("deps: javap %s: %w: %s", className, err, msg)
		}
		return "", fmt.Errorf("deps: javap %s: %w", className, err)
	}
	return stdout.String(), nil
}

func validateJavaClassName(className string) error {
	if className == "" {
		return errors.New("deps: class name must not be empty")
	}
	if strings.HasPrefix(className, "-") {
		return fmt.Errorf("deps: invalid class name %q: must not start with '-'", className)
	}
	if strings.ContainsAny(className, " \t\r\n\x00") {
		return fmt.Errorf("deps: invalid class name %q", className)
	}
	if strings.Contains(className, "..") {
		return fmt.Errorf("deps: invalid class name %q", className)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Actions & RunAction
// ---------------------------------------------------------------------------

// Actions returns the Maven sync and lifecycle build actions supported for mod.
func (p *MavenProvider) Actions(_ ModuleDescriptor) []BuildAction {
	return []BuildAction{
		{
			ID:             "reload",
			Label:          "Reload / Resolve Dependencies",
			Group:          "sync",
			Description:    "Resolve Maven dependencies into the local repository (mvn dependency:resolve -B)",
			NeedsLSPReload: true,
		},
		{
			ID:             "sources",
			Label:          "Download Sources (dependency:sources)",
			Group:          "sync",
			Description:    "Download -sources.jar archives for project dependencies (mvn dependency:sources -B)",
			NeedsLSPReload: true,
		},
		{
			ID:             "clean",
			Label:          "clean",
			Group:          "lifecycle",
			Description:    "Remove build outputs from target/",
			NeedsLSPReload: false,
		},
		{
			ID:             "validate",
			Label:          "validate",
			Group:          "lifecycle",
			Description:    "Validate project configuration and POM structure",
			NeedsLSPReload: false,
		},
		{
			ID:             "compile",
			Label:          "compile",
			Group:          "lifecycle",
			Description:    "Compile the project source code",
			NeedsLSPReload: false,
		},
		{
			ID:             "test",
			Label:          "test",
			Group:          "lifecycle",
			Description:    "Run project unit tests",
			NeedsLSPReload: false,
		},
		{
			ID:             "package",
			Label:          "package",
			Group:          "lifecycle",
			Description:    "Package compiled code into its distributable artifact",
			NeedsLSPReload: false,
		},
		{
			ID:             "verify",
			Label:          "verify",
			Group:          "lifecycle",
			Description:    "Run checks and integration tests on the packaged artifact",
			NeedsLSPReload: false,
		},
		{
			ID:             "install",
			Label:          "install",
			Group:          "lifecycle",
			Description:    "Install the packaged artifact into the local Maven repository",
			NeedsLSPReload: false,
		},
	}
}

func (p *MavenProvider) buildActionCommand(workDir, actionID string, opts ActionOpts) (bin string, args []string, err error) {
	var goal string
	switch actionID {
	case "reload":
		goal = "dependency:resolve"
	case "sources":
		goal = "dependency:sources"
	case "clean", "validate", "compile", "test", "package", "verify", "install":
		goal = actionID
	default:
		return "", nil, fmt.Errorf("%w: %q", ErrInvalidAction, actionID)
	}

	bin, configArgs, _ := p.resolveMavenCommandWithEnv(workDir, opts.Env)
	args = buildMavenCommandArgs(configArgs, goal, "-B")

	if len(opts.Profiles) > 0 {
		var cleanProfiles []string
		for _, prof := range opts.Profiles {
			prof = strings.TrimSpace(prof)
			if prof == "" {
				continue
			}
			if !isSafeMavenValue(prof) || strings.ContainsAny(prof, " \t") {
				return "", nil, fmt.Errorf("deps: invalid maven profile %q", prof)
			}
			cleanProfiles = append(cleanProfiles, prof)
		}
		if len(cleanProfiles) > 0 {
			args = append(args, "-P"+strings.Join(cleanProfiles, ","))
		}
	}

	if opts.SkipTests {
		args = append(args, "-DskipTests")
	}
	if opts.Offline {
		args = append(args, "-o")
	}
	for _, extra := range opts.ExtraArgs {
		extra = strings.TrimSpace(extra)
		if extra == "" {
			continue
		}
		if !isSafeMavenValue(extra) {
			return "", nil, fmt.Errorf("deps: invalid extra maven argument %q", extra)
		}
		args = append(args, extra)
	}

	return bin, args, nil
}

func buildMavenCommandArgs(configArgs []string, primary ...string) []string {
	hasBatch := false
	out := make([]string, 0, len(primary)+len(configArgs))
	for _, a := range primary {
		if a == "-B" || a == "--batch-mode" {
			hasBatch = true
		}
		out = append(out, a)
	}
	for _, a := range configArgs {
		if hasBatch && (a == "-B" || a == "--batch-mode") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// RunAction executes a Maven sync or lifecycle action and streams combined stdout/stderr to out.
func (p *MavenProvider) RunAction(ctx context.Context, mod ModuleDescriptor, actionID string, opts ActionOpts, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return errors.New("deps: maven module root directory is empty")
	}

	bin, args, err := p.buildActionCommand(workDir, actionID, opts)
	if err != nil {
		return err
	}
	return p.runCommandStream(ctx, workDir, opts.Env, out, bin, args...)
}

// ---------------------------------------------------------------------------
// CheckUpdates & ParseMavenVersionUpdates
// ---------------------------------------------------------------------------

// CheckUpdates queries available newer dependency versions using
// `mvn versions:display-dependency-updates -B`.
func (p *MavenProvider) CheckUpdates(ctx context.Context, mod ModuleDescriptor) ([]OutdatedDep, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workDir := moduleWorkDir(mod)
	if workDir == "" {
		return nil, errors.New("deps: maven module root directory is empty")
	}

	bin, extraConfigArgs, _ := p.resolveMavenCommandWithEnv(workDir, nil)
	args := buildMavenCommandArgs(extraConfigArgs, "versions:display-dependency-updates", "-B")

	out, err := p.runCommandOutput(ctx, workDir, nil, bin, args...)
	if err != nil {
		return nil, fmt.Errorf("deps: maven versions:display-dependency-updates: %w", err)
	}
	return ParseMavenVersionUpdates(string(out)), nil
}

// ParseMavenVersionUpdates parses the stdout of `mvn versions:display-dependency-updates -B`,
// supporting both single-line (`group:artifact ... 1.0 -> 2.0`) and wrapped two-line formats.
func ParseMavenVersionUpdates(raw string) []OutdatedDep {
	merged := make(map[string]OutdatedDep)
	record := func(id, current, latest string, direct bool) {
		if id == "" || current == "" || latest == "" || current == latest {
			return
		}
		if existing, ok := merged[id]; ok {
			existing.Direct = existing.Direct || direct
			if existing.Current == "" {
				existing.Current = current
			}
			if existing.Latest == "" {
				existing.Latest = latest
			}
			merged[id] = existing
			return
		}
		merged[id] = OutdatedDep{
			ID:      id,
			Current: current,
			Latest:  latest,
			Direct:  direct,
		}
	}

	var (
		pendingID      string
		pendingCurrent string
		inDepMgmt      bool
	)

	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		line = stripMavenLogInfoPrefix(line)
		trimmed := strings.TrimSpace(line)

		if trimmed == "" || strings.HasPrefix(trimmed, "---") {
			pendingID = ""
			pendingCurrent = ""
			continue
		}

		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "have newer versions") {
			if strings.Contains(lower, "in dependencies have newer versions") {
				inDepMgmt = false
			} else {
				inDepMgmt = true
			}
			pendingID = ""
			pendingCurrent = ""
			continue
		}

		if pendingID != "" {
			if pendingCurrent != "" {
				tok := firstWhitespaceToken(trimmed)
				if tok != "" && !strings.Contains(tok, ":") && !strings.HasPrefix(tok, "[") {
					record(pendingID, pendingCurrent, tok, !inDepMgmt)
					pendingID = ""
					pendingCurrent = ""
					continue
				}
			} else if cur, lat, ok := parseMavenVersionArrow(trimmed); ok {
				record(pendingID, cur, lat, !inDepMgmt)
				pendingID = ""
				continue
			}
			pendingID = ""
			pendingCurrent = ""
		}

		if strings.Contains(trimmed, "->") {
			left, right, _ := strings.Cut(trimmed, "->")
			ga, restLeft := splitFirstField(strings.TrimSpace(left))
			if isValidMavenGA(ga) {
				cur := extractMavenVersionFromDots(restLeft)
				lat := firstWhitespaceToken(right)
				if cur != "" && lat != "" {
					record(ga, cur, lat, !inDepMgmt)
					continue
				}
				if cur != "" && lat == "" {
					pendingID = ga
					pendingCurrent = cur
					continue
				}
			}
			continue
		}

		// Check for wrapped first line: "<group>:<artifact>" or "<group>:<artifact> ..."
		ga, rest := splitFirstField(trimmed)
		if isValidMavenGA(ga) {
			rest = strings.TrimSpace(rest)
			if rest == "" || isAllDots(rest) {
				pendingID = ga
				pendingCurrent = ""
			}
		}
	}

	if len(merged) == 0 {
		return nil
	}

	out := make([]OutdatedDep, 0, len(merged))
	for _, dep := range merged {
		out = append(out, dep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Direct != out[j].Direct {
			return out[i].Direct
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func parseMavenVersionArrow(s string) (current, latest string, ok bool) {
	left, right, found := strings.Cut(s, "->")
	if !found {
		return "", "", false
	}
	current = extractMavenVersionFromDots(left)
	latest = firstWhitespaceToken(right)
	if current == "" || latest == "" || strings.Contains(current, ":") {
		return "", "", false
	}
	return current, latest, true
}

func extractMavenVersionFromDots(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, ". \t")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	last := fields[len(fields)-1]
	if isAllDots(last) {
		return ""
	}
	return last
}

func splitFirstField(s string) (first, rest string) {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		return s[:idx], strings.TrimSpace(s[idx+1:])
	}
	return s, ""
}

func isValidMavenGA(s string) bool {
	if s == "" || strings.Count(s, ":") != 1 {
		return false
	}
	g, a, _ := strings.Cut(s, ":")
	if !isValidMavenCoordPart(g) || !isValidMavenCoordPart(a) {
		return false
	}
	// Reject URL schemes or bracketed log prefixes.
	if strings.HasPrefix(g, "[") || strings.HasPrefix(g, "-") || strings.ContainsAny(s, "/\\") {
		return false
	}
	return true
}

func isAllDots(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '.' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Command execution & environment helpers
// ---------------------------------------------------------------------------

func (p *MavenProvider) runCommandOutput(ctx context.Context, workDir string, extraEnv map[string]string, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.Env = p.buildEnv(extraEnv)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (p *MavenProvider) runCommandStream(ctx context.Context, workDir string, extraEnv map[string]string, out io.Writer, bin string, args ...string) error {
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

func (p *MavenProvider) buildEnv(extra map[string]string) []string {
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

func (p *MavenProvider) envValue(key string, extra map[string]string) string {
	if extra != nil {
		if v := strings.TrimSpace(extra[key]); v != "" {
			return v
		}
	}
	if p.EnvOverrides != nil {
		if overrides := p.EnvOverrides(); overrides != nil {
			if v := strings.TrimSpace(overrides[key]); v != "" {
				return v
			}
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
