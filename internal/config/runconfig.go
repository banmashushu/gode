package config

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// DebugPathMapping maps a local workspace source path to a remote/container build path.
type DebugPathMapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// RunConfig describes one Run/Debug/Task configuration saved per workspace.
// Existing Go-focused fields (Mode, Package, Args, Env, BuildFlags, WorkDir)
// are preserved alongside generalized multi-language command fields (Kind,
// Command, CommandArgs, CommandEnv, WorkingDir, AutoDetected).
type RunConfig struct {
	Name       string `json:"name"`
	Kind       string `json:"kind,omitempty"`        // "go-run", "go-test", "go-build", "go-remote", "command"
	Mode       string `json:"mode"`                  // legacy: "debug" (go run / dlv debug), "test", or "remote"
	Package    string `json:"package"`               // e.g. "./cmd/gode" or "./..."
	Args       string `json:"args,omitempty"`        // CLI arguments passed to program (legacy string)
	Env        string `json:"env,omitempty"`         // semicolon or newline separated KEY=VALUE (legacy string)
	BuildFlags string `json:"build_flags,omitempty"` // e.g. "-tags=integration"
	WorkDir    string `json:"work_dir,omitempty"`    // optional override working dir (legacy)

	// Remote Delve debug fields (Kind == "go-remote")
	RemoteAddr           string             `json:"remote_addr,omitempty"`            // e.g. "127.0.0.1:2345"
	SubstitutePath       []DebugPathMapping `json:"substitute_path,omitempty"`        // local <-> remote source path mappings
	HideSystemGoroutines *bool              `json:"hide_system_goroutines,omitempty"` // nil uses default; explicit true/false overrides

	// Generalized multi-language / shell command fields
	Command      string   `json:"command,omitempty"`       // executable or command name (e.g. "npm", "cargo", "make")
	CommandArgs  []string `json:"command_args,omitempty"`  // structured command arguments
	CommandEnv   []string `json:"command_env,omitempty"`   // structured KEY=VALUE entries
	WorkingDir   string   `json:"working_dir,omitempty"`   // preferred working dir override
	AutoDetected bool     `json:"auto_detected,omitempty"` // true when discovered from project manifests
}

// EffectiveKind resolves Kind, inferring from Command, RemoteAddr, and legacy Mode if unset.
func (rc RunConfig) EffectiveKind() string {
	switch strings.ToLower(strings.TrimSpace(rc.Kind)) {
	case "go-run", "go-test", "go-build", "go-remote", "command":
		return strings.ToLower(strings.TrimSpace(rc.Kind))
	}
	if strings.TrimSpace(rc.Command) != "" {
		return "command"
	}
	if strings.EqualFold(strings.TrimSpace(rc.Mode), "remote") || strings.TrimSpace(rc.RemoteAddr) != "" {
		return "go-remote"
	}
	if strings.EqualFold(strings.TrimSpace(rc.Mode), "test") {
		return "go-test"
	}
	return "go-run"
}

// EffectiveArgs returns structured CommandArgs if present, else SplitArgs(Args).
func (rc RunConfig) EffectiveArgs() []string {
	if len(rc.CommandArgs) > 0 {
		return append([]string(nil), rc.CommandArgs...)
	}
	return SplitArgs(rc.Args)
}

// EffectiveEnv merges legacy Env string entries with structured CommandEnv entries.
func (rc RunConfig) EffectiveEnv() map[string]string {
	out := ParseEnvMap(rc.Env)
	for _, entry := range rc.CommandEnv {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if k, v, ok := strings.Cut(entry, "="); ok {
			k = strings.TrimSpace(k)
			if k != "" {
				if out == nil {
					out = make(map[string]string)
				}
				out[k] = strings.TrimSpace(v)
			}
		}
	}
	return out
}

// EffectiveWorkDir returns WorkingDir if set, otherwise legacy WorkDir.
func (rc RunConfig) EffectiveWorkDir() string {
	if wd := strings.TrimSpace(rc.WorkingDir); wd != "" {
		return wd
	}
	return strings.TrimSpace(rc.WorkDir)
}

// ShellCommand renders rc as a single shell command line suitable for running in a terminal.
func (rc RunConfig) ShellCommand() string {
	var parts []string
	envMap := rc.EffectiveEnv()
	if len(envMap) > 0 {
		keys := make([]string, 0, len(envMap))
		for k := range envMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, shellQuote(envMap[k])))
		}
	}

	kind := rc.EffectiveKind()
	pkg := strings.TrimSpace(rc.Package)
	if pkg == "" {
		pkg = "."
	}
	switch kind {
	case "command":
		if cmd := strings.TrimSpace(rc.Command); cmd != "" {
			parts = append(parts, cmd)
		}
		for _, a := range rc.EffectiveArgs() {
			parts = append(parts, shellQuote(a))
		}
	case "go-test":
		parts = append(parts, "go", "test", "-v")
		if bf := strings.TrimSpace(rc.BuildFlags); bf != "" {
			parts = append(parts, bf)
		}
		parts = append(parts, pkg)
		for _, a := range rc.EffectiveArgs() {
			parts = append(parts, shellQuote(a))
		}
	case "go-build":
		parts = append(parts, "go", "build")
		if bf := strings.TrimSpace(rc.BuildFlags); bf != "" {
			parts = append(parts, bf)
		}
		parts = append(parts, pkg)
		for _, a := range rc.EffectiveArgs() {
			parts = append(parts, shellQuote(a))
		}
	case "go-remote":
		addr := strings.TrimSpace(rc.RemoteAddr)
		if addr == "" {
			addr = "127.0.0.1:2345"
		}
		parts = append(parts, "dlv", "connect", shellQuote(addr))
	default: // "go-run"
		parts = append(parts, "go", "run")
		if bf := strings.TrimSpace(rc.BuildFlags); bf != "" {
			parts = append(parts, bf)
		}
		parts = append(parts, pkg)
		for _, a := range rc.EffectiveArgs() {
			parts = append(parts, shellQuote(a))
		}
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\n\"'\\$`&|;<>()?*[]{}!") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(s) + `"`
}

// RunConfigStore holds all Run/Debug configurations for one workspace root.
type RunConfigStore struct {
	Active  string      `json:"active,omitempty"`
	Configs []RunConfig `json:"configs,omitempty"`
}

func runConfigPath(rootDir string) string {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		abs = rootDir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	base := filepath.Dir(DefaultPath())
	return filepath.Join(base, "runconfigs", hex.EncodeToString(sum[:8])+".json")
}

// LoadRunConfigs loads saved run configurations for rootDir.
func LoadRunConfigs(rootDir string) RunConfigStore {
	data, err := os.ReadFile(runConfigPath(rootDir))
	if err != nil {
		return RunConfigStore{}
	}
	var st RunConfigStore
	if err := json.Unmarshal(data, &st); err != nil {
		return RunConfigStore{}
	}
	return st
}

// SaveRunConfigs atomically persists st for rootDir using temp-file + fsync + rename.
func SaveRunConfigs(rootDir string, st RunConfigStore) error {
	p := runConfigPath(rootDir)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, append(b, '\n'), 0o644)
}

// DetectProjectRunConfigs scans root for Go, Node.js, Rust, Python, Java/JVM
// (Maven/Gradle), and Make project manifests (go.mod, package.json, Cargo.toml,
// pyproject.toml, pom.xml, build.gradle(.kts), Makefile) and returns
// ready-to-run task configurations.
func DetectProjectRunConfigs(root string) []RunConfig {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	var out []RunConfig
	out = append(out, detectGoRunConfigs(root)...)
	out = append(out, detectPackageJSONRunConfigs(root)...)
	out = append(out, detectCargoRunConfigs(root)...)
	out = append(out, detectPythonRunConfigs(root)...)
	out = append(out, detectMavenRunConfigs(root)...)
	out = append(out, detectGradleRunConfigs(root)...)
	out = append(out, detectMakefileRunConfigs(root)...)
	return out
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func detectGoRunConfigs(root string) []RunConfig {
	if !fileExists(filepath.Join(root, "go.mod")) && !fileExists(filepath.Join(root, "go.work")) {
		return nil
	}
	var out []RunConfig
	if hasGoMainPackage(root) {
		out = append(out, RunConfig{
			Name:         "Go Run: " + filepath.Base(root),
			Kind:         "go-run",
			Mode:         "debug",
			Package:      ".",
			AutoDetected: true,
		})
	}
	// Discover ./cmd/<app> main packages.
	if entries, err := os.ReadDir(filepath.Join(root, "cmd")); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() && hasGoMainPackage(filepath.Join(root, "cmd", e.Name())) {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			out = append(out, RunConfig{
				Name:         "Go Run: cmd/" + name,
				Kind:         "go-run",
				Mode:         "debug",
				Package:      "./cmd/" + name,
				AutoDetected: true,
			})
		}
	}
	out = append(out,
		RunConfig{
			Name:         "Go Test (./...)",
			Kind:         "go-test",
			Mode:         "test",
			Package:      "./...",
			AutoDetected: true,
		},
		RunConfig{
			Name:         "Go Build (./...)",
			Kind:         "go-build",
			Mode:         "debug",
			Package:      "./...",
			AutoDetected: true,
		},
	)
	return out
}

func hasGoMainPackage(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for i := 0; i < 40 && sc.Scan(); i++ {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "package ") {
				fields := strings.Fields(line)
				_ = f.Close()
				if len(fields) >= 2 && fields[1] == "main" {
					return true
				}
				break
			}
		}
		_ = f.Close()
	}
	return false
}

func detectPackageJSONRunConfigs(root string) []RunConfig {
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return nil
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil || len(pkg.Scripts) == 0 {
		return nil
	}
	pm := "npm"
	switch {
	case fileExists(filepath.Join(root, "pnpm-lock.yaml")):
		pm = "pnpm"
	case fileExists(filepath.Join(root, "yarn.lock")):
		pm = "yarn"
	case fileExists(filepath.Join(root, "bun.lockb")) || fileExists(filepath.Join(root, "bun.lock")):
		pm = "bun"
	}

	priority := []string{"dev", "start", "build", "test", "lint", "typecheck"}
	seen := map[string]bool{}
	ordered := make([]string, 0, len(pkg.Scripts))
	for _, k := range priority {
		if _, ok := pkg.Scripts[k]; ok {
			ordered = append(ordered, k)
			seen[k] = true
		}
	}
	rest := make([]string, 0, len(pkg.Scripts))
	for k := range pkg.Scripts {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	ordered = append(ordered, rest...)

	out := make([]RunConfig, 0, len(ordered))
	for _, script := range ordered {
		args := []string{"run", script}
		out = append(out, RunConfig{
			Name:         fmt.Sprintf("%s: %s", pm, script),
			Kind:         "command",
			Command:      pm,
			CommandArgs:  args,
			Args:         strings.Join(args, " "),
			AutoDetected: true,
		})
	}
	return out
}

func detectCargoRunConfigs(root string) []RunConfig {
	if !fileExists(filepath.Join(root, "Cargo.toml")) {
		return nil
	}
	return []RunConfig{
		{Name: "Cargo Run", Kind: "command", Command: "cargo", CommandArgs: []string{"run"}, Args: "run", AutoDetected: true},
		{Name: "Cargo Test", Kind: "command", Command: "cargo", CommandArgs: []string{"test"}, Args: "test", AutoDetected: true},
		{Name: "Cargo Build", Kind: "command", Command: "cargo", CommandArgs: []string{"build"}, Args: "build", AutoDetected: true},
		{Name: "Cargo Clippy", Kind: "command", Command: "cargo", CommandArgs: []string{"clippy"}, Args: "clippy", AutoDetected: true},
	}
}

func detectPythonRunConfigs(root string) []RunConfig {
	pyprojectPath := filepath.Join(root, "pyproject.toml")
	if !fileExists(pyprojectPath) {
		return nil
	}
	var out []RunConfig
	useUV := fileExists(filepath.Join(root, "uv.lock"))
	if useUV {
		out = append(out, RunConfig{
			Name:         "Python: uv run pytest",
			Kind:         "command",
			Command:      "uv",
			CommandArgs:  []string{"run", "pytest"},
			Args:         "run pytest",
			AutoDetected: true,
		})
	} else {
		out = append(out, RunConfig{
			Name:         "Python: pytest",
			Kind:         "command",
			Command:      "pytest",
			AutoDetected: true,
		})
	}

	// Extract [project.scripts] or [tool.poetry.scripts] console entrypoints.
	if data, err := os.ReadFile(pyprojectPath); err == nil {
		inScripts := false
		var scripts []string
		sc := bufio.NewScanner(strings.NewReader(string(data)))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				inScripts = line == "[project.scripts]" || line == "[tool.poetry.scripts]"
				continue
			}
			if inScripts {
				if k, _, ok := strings.Cut(line, "="); ok {
					name := strings.Trim(strings.TrimSpace(k), `"'`)
					if name != "" {
						scripts = append(scripts, name)
					}
				}
			}
		}
		sort.Strings(scripts)
		for _, name := range scripts {
			if useUV {
				out = append(out, RunConfig{
					Name:         "Python: " + name,
					Kind:         "command",
					Command:      "uv",
					CommandArgs:  []string{"run", name},
					Args:         "run " + name,
					AutoDetected: true,
				})
			} else {
				out = append(out, RunConfig{
					Name:         "Python: " + name,
					Kind:         "command",
					Command:      name,
					AutoDetected: true,
				})
			}
		}
	}
	return out
}

func mavenCommand(root, goos string) string {
	if goos == "windows" {
		if fileExists(filepath.Join(root, "mvnw.cmd")) {
			return "mvnw.cmd"
		}
		return "mvn"
	}
	if fileExists(filepath.Join(root, "mvnw")) {
		return "./mvnw"
	}
	return "mvn"
}

func detectMavenRunConfigs(root string) []RunConfig {
	pomPath := filepath.Join(root, "pom.xml")
	if !fileExists(pomPath) {
		return nil
	}
	cmd := mavenCommand(root, runtime.GOOS)
	out := make([]RunConfig, 0, 4)
	if data, err := os.ReadFile(pomPath); err == nil {
		content := string(data)
		if strings.Contains(content, "spring-boot-maven-plugin") ||
			strings.Contains(content, "spring-boot-starter") {
			out = append(out, RunConfig{
				Name:         "Maven: Spring Boot Run",
				Kind:         "command",
				Command:      cmd,
				CommandArgs:  []string{"spring-boot:run"},
				Args:         "spring-boot:run",
				AutoDetected: true,
			})
		}
	}
	out = append(out,
		RunConfig{Name: "Maven: Test", Kind: "command", Command: cmd, CommandArgs: []string{"test"}, Args: "test", AutoDetected: true},
		RunConfig{Name: "Maven: Clean Package", Kind: "command", Command: cmd, CommandArgs: []string{"clean", "package", "-DskipTests"}, Args: "clean package -DskipTests", AutoDetected: true},
		RunConfig{Name: "Maven: Clean Compile", Kind: "command", Command: cmd, CommandArgs: []string{"clean", "compile"}, Args: "clean compile", AutoDetected: true},
	)
	return out
}

func gradleCommand(root, goos string) string {
	if goos == "windows" {
		if fileExists(filepath.Join(root, "gradlew.bat")) {
			return "gradlew.bat"
		}
		return "gradle"
	}
	if fileExists(filepath.Join(root, "gradlew")) {
		return "./gradlew"
	}
	return "gradle"
}

func detectGradleRunConfigs(root string) []RunConfig {
	buildGradle := filepath.Join(root, "build.gradle")
	buildGradleKts := filepath.Join(root, "build.gradle.kts")
	hasGradle := fileExists(buildGradle) ||
		fileExists(buildGradleKts) ||
		fileExists(filepath.Join(root, "settings.gradle")) ||
		fileExists(filepath.Join(root, "settings.gradle.kts"))
	if !hasGradle {
		return nil
	}
	cmd := gradleCommand(root, runtime.GOOS)
	out := make([]RunConfig, 0, 4)
	for _, p := range []string{buildGradle, buildGradleKts} {
		if data, err := os.ReadFile(p); err == nil {
			content := string(data)
			if strings.Contains(content, "org.springframework.boot") ||
				strings.Contains(content, "bootRun") {
				out = append(out, RunConfig{
					Name:         "Gradle: bootRun",
					Kind:         "command",
					Command:      cmd,
					CommandArgs:  []string{"bootRun"},
					Args:         "bootRun",
					AutoDetected: true,
				})
				break
			}
		}
	}
	out = append(out,
		RunConfig{Name: "Gradle: Test", Kind: "command", Command: cmd, CommandArgs: []string{"test"}, Args: "test", AutoDetected: true},
		RunConfig{Name: "Gradle: Build", Kind: "command", Command: cmd, CommandArgs: []string{"build"}, Args: "build", AutoDetected: true},
		RunConfig{Name: "Gradle: Clean Build", Kind: "command", Command: cmd, CommandArgs: []string{"clean", "build"}, Args: "clean build", AutoDetected: true},
	)
	return out
}

func detectMakefileRunConfigs(root string) []RunConfig {
	makePath := filepath.Join(root, "Makefile")
	if !fileExists(makePath) {
		makePath = filepath.Join(root, "GNUmakefile")
		if !fileExists(makePath) {
			return nil
		}
	}
	f, err := os.Open(makePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	seen := map[string]bool{}
	var targets []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		// Skip variable assignments like FOO := bar or FOO ::= bar
		if colon+1 < len(line) && line[colon+1] == '=' {
			continue
		}
		lhs := strings.TrimSpace(line[:colon])
		if lhs == "" || strings.HasPrefix(lhs, ".") || strings.HasPrefix(lhs, "_") ||
			strings.ContainsAny(lhs, " \t$%=") {
			continue
		}
		if !seen[lhs] {
			seen[lhs] = true
			targets = append(targets, lhs)
		}
	}

	priority := []string{"all", "build", "run", "dev", "test", "lint", "clean"}
	ordered := make([]string, 0, len(targets))
	added := map[string]bool{}
	for _, p := range priority {
		if seen[p] {
			ordered = append(ordered, p)
			added[p] = true
		}
	}
	for _, t := range targets {
		if !added[t] {
			ordered = append(ordered, t)
		}
	}
	const maxMakeTargets = 12
	if len(ordered) > maxMakeTargets {
		ordered = ordered[:maxMakeTargets]
	}

	out := make([]RunConfig, 0, len(ordered))
	for _, target := range ordered {
		out = append(out, RunConfig{
			Name:         "Make: " + target,
			Kind:         "command",
			Command:      "make",
			CommandArgs:  []string{target},
			Args:         target,
			AutoDetected: true,
		})
	}
	return out
}

// SplitArgs splits a shell-like argument string supporting single and double quotes.
func SplitArgs(raw string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	inTok := false
	for _, r := range raw {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
			inTok = true
		case r == ' ' || r == '\t' || r == '\n':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

// ParseEnvMap parses "KEY=VAL;KEY2=VAL2" (or newline-separated) into a map.
func ParseEnvMap(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := make(map[string]string)
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == '\n' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if k, v, ok := strings.Cut(part, "="); ok {
			k = strings.TrimSpace(k)
			if k != "" {
				out[k] = strings.TrimSpace(v)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseSubstitutePaths parses newline- or semicolon-separated "localPath=remotePath"
// entries into DebugPathMapping rules.
func ParseSubstitutePaths(raw string) []DebugPathMapping {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []DebugPathMapping
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == '\n' || r == '\r' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		from, to, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		from = strings.TrimSpace(from)
		to = strings.TrimSpace(to)
		if from == "" || to == "" {
			continue
		}
		out = append(out, DebugPathMapping{From: from, To: to})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FormatSubstitutePaths renders mappings into a semicolon-separated "from=to" string
// suitable for single-line UI inputs and reversible via ParseSubstitutePaths.
func FormatSubstitutePaths(mappings []DebugPathMapping) string {
	if len(mappings) == 0 {
		return ""
	}
	parts := make([]string, 0, len(mappings))
	for _, m := range mappings {
		from := strings.TrimSpace(m.From)
		to := strings.TrimSpace(m.To)
		if from == "" || to == "" {
			continue
		}
		parts = append(parts, from+"="+to)
	}
	return strings.Join(parts, "; ")
}
