package deps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMavenProviderDetectMultiModuleAndInheritance(t *testing.T) {
	root := t.TempDir()

	rootPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.acme.platform</groupId>
  <artifactId>acme-parent</artifactId>
  <version>${revision}</version>
  <packaging>pom</packaging>

  <properties>
    <revision>2.4.0-SNAPSHOT</revision>
    <guava.version>33.1.0-jre</guava.version>
    <slf4j.version>2.0.12</slf4j.version>
  </properties>

  <modules>
    <module>core</module>
    <module>web</module>
    <module>nested</module>
  </modules>

  <profiles>
    <profile><id>dev</id></profile>
    <profile><id>prod</id></profile>
    <profile><id>dev</id></profile>
  </profiles>
</project>
`
	corePOM := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.acme.platform</groupId>
    <artifactId>acme-parent</artifactId>
    <version>2.4.0-SNAPSHOT</version>
  </parent>
  <artifactId>acme-core</artifactId>
  <dependencies>
    <dependency>
      <groupId>com.google.guava</groupId>
      <artifactId>guava</artifactId>
      <version>${guava.version}</version>
    </dependency>
    <dependency>
      <groupId>${project.groupId}</groupId>
      <artifactId>acme-spi</artifactId>
      <version>${project.version}</version>
      <scope>runtime</scope>
    </dependency>
  </dependencies>
</project>
`
	webPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.acme.platform</groupId>
    <artifactId>acme-parent</artifactId>
    <version>2.4.0-SNAPSHOT</version>
  </parent>
  <artifactId>acme-web</artifactId>
  <version>2.5.0</version>
  <profiles>
    <profile><id>docker</id></profile>
  </profiles>
</project>
`
	nestedPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.acme.platform</groupId>
    <artifactId>acme-parent</artifactId>
    <version>2.4.0-SNAPSHOT</version>
  </parent>
  <artifactId>acme-nested</artifactId>
  <packaging>pom</packaging>
  <modules>
    <module>leaf</module>
  </modules>
</project>
`
	leafPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.acme.platform</groupId>
    <artifactId>acme-nested</artifactId>
    <version>2.4.0-SNAPSHOT</version>
  </parent>
  <artifactId>acme-leaf</artifactId>
</project>
`
	writeFileForTest(t, filepath.Join(root, "pom.xml"), rootPOM)
	writeFileForTest(t, filepath.Join(root, "core", "pom.xml"), corePOM)
	writeFileForTest(t, filepath.Join(root, "web", "pom.xml"), webPOM)
	writeFileForTest(t, filepath.Join(root, "nested", "pom.xml"), nestedPOM)
	writeFileForTest(t, filepath.Join(root, "nested", "leaf", "pom.xml"), leafPOM)

	p := NewMavenProvider()
	start := time.Now()
	mods, ok := p.Detect(root)
	elapsed := time.Since(start)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect = (%+v, %v), want 1 root module", mods, ok)
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("Detect took %v, expected pure-Go fast scan", elapsed)
	}

	m := mods[0]
	if m.ProviderID != "maven" || m.DisplayName != "Maven" {
		t.Errorf("unexpected provider metadata: %+v", m)
	}
	if m.Name != "acme-parent" || m.Version != "2.4.0-SNAPSHOT" {
		t.Errorf("root Name/Version = (%q, %q), want (acme-parent, 2.4.0-SNAPSHOT)", m.Name, m.Version)
	}
	if !reflect.DeepEqual(m.Profiles, []string{"dev", "prod"}) {
		t.Errorf("root Profiles = %v, want [dev prod]", m.Profiles)
	}
	if len(m.Children) != 3 {
		t.Fatalf("expected 3 children, got %d: %+v", len(m.Children), m.Children)
	}

	// core inherits version from parent.
	if m.Children[0].Name != "acme-core" || m.Children[0].Version != "2.4.0-SNAPSHOT" {
		t.Errorf("core child = %+v", m.Children[0])
	}
	// web overrides version and declares its own profile.
	if m.Children[1].Name != "acme-web" || m.Children[1].Version != "2.5.0" || !reflect.DeepEqual(m.Children[1].Profiles, []string{"docker"}) {
		t.Errorf("web child = %+v", m.Children[1])
	}
	// nested has leaf child.
	if m.Children[2].Name != "acme-nested" || len(m.Children[2].Children) != 1 || m.Children[2].Children[0].Name != "acme-leaf" {
		t.Errorf("nested child = %+v", m.Children[2])
	}

	// Verify effective POM property interpolation & parent inheritance directly on core/pom.xml.
	effCore, err := loadEffectivePOM(filepath.Join(root, "core", "pom.xml"), nil, 0, nil)
	if err != nil {
		t.Fatalf("loadEffectivePOM(core): %v", err)
	}
	if effCore.GroupID != "com.acme.platform" || effCore.Version != "2.4.0-SNAPSHOT" {
		t.Errorf("effCore coords = (%q, %q)", effCore.GroupID, effCore.Version)
	}
	if len(effCore.Dependencies) != 2 {
		t.Fatalf("effCore.Dependencies len = %d, want 2: %+v", len(effCore.Dependencies), effCore.Dependencies)
	}
	if effCore.Dependencies[0].Version != "33.1.0-jre" || effCore.Dependencies[0].Scope != "compile" {
		t.Errorf("dep[0] = %+v, want guava 33.1.0-jre compile", effCore.Dependencies[0])
	}
	if effCore.Dependencies[1].GroupID != "com.acme.platform" || effCore.Dependencies[1].Version != "2.4.0-SNAPSHOT" || effCore.Dependencies[1].Scope != "runtime" {
		t.Errorf("dep[1] = %+v, want com.acme.platform:acme-spi 2.4.0-SNAPSHOT runtime", effCore.Dependencies[1])
	}
}

func TestMavenProviderDetectCycleGuardMaxDepthAndSubdirs(t *testing.T) {
	p := NewMavenProvider()

	// 1. Cycle guard: root -> sub -> .. (points back to root).
	cycDir := t.TempDir()
	writeFileForTest(t, filepath.Join(cycDir, "pom.xml"), `<project><artifactId>cyc-root</artifactId><version>1.0</version><modules><module>sub</module></modules></project>`)
	writeFileForTest(t, filepath.Join(cycDir, "sub", "pom.xml"), `<project><artifactId>cyc-sub</artifactId><version>1.0</version><modules><module>..</module></modules></project>`)
	cycMods, ok := p.Detect(cycDir)
	if !ok || len(cycMods) != 1 || len(cycMods[0].Children) != 1 || len(cycMods[0].Children[0].Children) != 0 {
		t.Fatalf("cycle guard failed: got (%+v, %v)", cycMods, ok)
	}

	// 2. Max depth 6 guard: build 8-level chain (depth 0..7), must stop expanding past depth 6.
	deepDir := t.TempDir()
	cur := deepDir
	for level := 0; level <= 8; level++ {
		modTag := ""
		if level < 8 {
			modTag = fmt.Sprintf("<modules><module>lvl%d</module></modules>", level+1)
		}
		pom := fmt.Sprintf("<project><artifactId>mod-%d</artifactId><version>1.0</version>%s</project>", level, modTag)
		writeFileForTest(t, filepath.Join(cur, "pom.xml"), pom)
		cur = filepath.Join(cur, fmt.Sprintf("lvl%d", level+1))
	}
	deepMods, ok := p.Detect(deepDir)
	if !ok || len(deepMods) != 1 {
		t.Fatalf("Detect deepDir failed: (%+v, %v)", deepMods, ok)
	}
	maxSeen := 0
	var measure func(m ModuleDescriptor, d int)
	measure = func(m ModuleDescriptor, d int) {
		if d > maxSeen {
			maxSeen = d
		}
		for _, c := range m.Children {
			measure(c, d+1)
		}
	}
	measure(deepMods[0], 0)
	if maxSeen != mavenMaxModuleDepth {
		t.Errorf("max detected depth = %d, want %d", maxSeen, mavenMaxModuleDepth)
	}

	// 3. Monorepo without root pom.xml scans 1 level of subdirs and skips .git/target/node_modules.
	monoDir := t.TempDir()
	writeFileForTest(t, filepath.Join(monoDir, "service-a", "pom.xml"), `<project><artifactId>service-a</artifactId><version>1.0</version></project>`)
	writeFileForTest(t, filepath.Join(monoDir, "service-b", "pom.xml"), `<project><artifactId>service-b</artifactId><version>2.0</version></project>`)
	writeFileForTest(t, filepath.Join(monoDir, ".git", "pom.xml"), `<project><artifactId>ignored-git</artifactId></project>`)
	writeFileForTest(t, filepath.Join(monoDir, "target", "pom.xml"), `<project><artifactId>ignored-target</artifactId></project>`)
	writeFileForTest(t, filepath.Join(monoDir, "node_modules", "pom.xml"), `<project><artifactId>ignored-node</artifactId></project>`)

	monoMods, ok := p.Detect(monoDir)
	if !ok || len(monoMods) != 2 {
		t.Fatalf("Detect monoDir = (%+v, %v), want 2", monoMods, ok)
	}
	if monoMods[0].Name != "service-a" || monoMods[1].Name != "service-b" {
		t.Errorf("unexpected monoMods: %+v", monoMods)
	}

	// 4. Empty directory returns false.
	if got, ok := p.Detect(t.TempDir()); ok || len(got) != 0 {
		t.Fatalf("Detect(empty) = (%+v, %v), want (nil, false)", got, ok)
	}
}

func TestMavenWrapperAndConfigResolution(t *testing.T) {
	if got := mavenWrapperFilename("windows"); got != "mvnw.cmd" {
		t.Errorf("mavenWrapperFilename(windows) = %q, want mvnw.cmd", got)
	}
	if got := mavenWrapperFilename("darwin"); got != "mvnw" {
		t.Errorf("mavenWrapperFilename(darwin) = %q, want mvnw", got)
	}

	root := t.TempDir()
	wrapperName := mavenWrapperFilename(runtime.GOOS)
	wrapperPath := filepath.Join(root, wrapperName)
	writeFileForTest(t, wrapperPath, "#!/bin/sh\n")
	writeFileForTest(t, filepath.Join(root, ".mvn", "maven.config"), `
# Parallel build config
-T 1C
--no-transfer-progress -Dfoo="bar baz"
`)
	subDir := filepath.Join(root, "services", "billing")
	writeFileForTest(t, filepath.Join(subDir, "pom.xml"), `<project><artifactId>billing</artifactId></project>`)

	settingsPath := filepath.Join(root, "custom-settings.xml")
	repoLocal := filepath.Join(root, "local-repo")

	p := NewMavenProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"MAVEN_SETTINGS_PATH": settingsPath,
			"MAVEN_REPO_LOCAL":    repoLocal,
		}
	}

	// Resolving from nested submodule walks up to parent containing .mvn + wrapper.
	bin, extra := p.resolveMavenCommand(subDir)
	if bin != wrapperPath {
		t.Errorf("bin = %q, want %q", bin, wrapperPath)
	}
	wantExtra := []string{
		"-T", "1C",
		"--no-transfer-progress", "-Dfoo=bar baz",
		"-s", settingsPath,
		"-Dmaven.repo.local=" + repoLocal,
	}
	if !reflect.DeepEqual(extra, wantExtra) {
		t.Errorf("extraConfigArgs = %#v, want %#v", extra, wantExtra)
	}

	// Without wrapper in directory tree, falls back to MvnBin, then "mvn".
	plainDir := t.TempDir()
	p2 := NewMavenProvider()
	p2.MvnBin = "/opt/apache-maven/bin/mvn"
	if gotBin, _ := p2.resolveMavenCommand(plainDir); gotBin != "/opt/apache-maven/bin/mvn" {
		t.Errorf("MvnBin fallback = %q, want /opt/apache-maven/bin/mvn", gotBin)
	}
	p3 := NewMavenProvider()
	if gotBin, _ := p3.resolveMavenCommand(plainDir); gotBin != "mvn" {
		t.Errorf("default fallback = %q, want mvn", gotBin)
	}
}

func TestMavenSettingsLocalRepository(t *testing.T) {
	dir := t.TempDir()
	fakeHome := filepath.Join(dir, "fakehome")

	// 1. Custom settings.xml with explicit <localRepository>.
	customRepo := filepath.Join(dir, "corp-m2-repo")
	settingsPath := filepath.Join(dir, "settings.xml")
	writeFileForTest(t, settingsPath, fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<settings xmlns="http://maven.apache.org/SETTINGS/1.0.0">
  <localRepository>%s</localRepository>
</settings>
`, customRepo))

	p := NewMavenProvider()
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"MAVEN_SETTINGS_PATH": settingsPath,
		}
	}
	if got := p.resolveLocalRepo(nil); got != filepath.Clean(customRepo) {
		t.Errorf("resolveLocalRepo from settings.xml = %q, want %q", got, filepath.Clean(customRepo))
	}

	// 2. ${user.home} placeholder inside <localRepository>.
	placeholderSettings := `<?xml version="1.0"?>
<settings>
  <localRepository>${user.home}/.m2/custom-cache</localRepository>
</settings>
`
	gotPlaceholder, err := parseMavenSettingsLocalRepoBytes([]byte(placeholderSettings), fakeHome)
	if err != nil {
		t.Fatalf("parseMavenSettingsLocalRepoBytes: %v", err)
	}
	wantPlaceholder := filepath.Join(fakeHome, ".m2", "custom-cache")
	if gotPlaceholder != wantPlaceholder {
		t.Errorf("placeholder repo = %q, want %q", gotPlaceholder, wantPlaceholder)
	}

	// 3. MAVEN_REPO_LOCAL overrides settings.xml.
	overrideRepo := filepath.Join(dir, "override-repo")
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"MAVEN_SETTINGS_PATH": settingsPath,
			"MAVEN_REPO_LOCAL":    overrideRepo,
		}
	}
	if got := p.resolveLocalRepo(nil); got != filepath.Clean(overrideRepo) {
		t.Errorf("resolveLocalRepo with MAVEN_REPO_LOCAL = %q, want %q", got, filepath.Clean(overrideRepo))
	}
}

func TestParseMavenDependencyTree(t *testing.T) {
	localRepo := t.TempDir()

	// Create a real -sources.jar for guava only, to verify conditional SourcesPath detection.
	guavaDir := filepath.Join(localRepo, "com", "google", "guava", "guava", "33.1.0-jre")
	guavaSourcesJar := filepath.Join(guavaDir, "guava-33.1.0-jre-sources.jar")
	writeFileForTest(t, guavaSourcesJar, "placeholder")

	// Create a classifier jar for netty-transport-native-epoll.
	nettyDir := filepath.Join(localRepo, "io", "netty", "netty-transport-native-epoll", "4.1.109.Final")
	nettyClassifiedJar := filepath.Join(nettyDir, "netty-transport-native-epoll-4.1.109.Final-linux-x86_64.jar")
	writeFileForTest(t, nettyClassifiedJar, "placeholder")

	rawTree := `
[INFO] Scanning for projects...
[INFO]
[INFO] -----------------------< com.acme:demo-service >------------------------
[INFO] Building demo-service 1.0.0-SNAPSHOT
[INFO] --- dependency:3.6.1:tree (default-cli) @ demo-service ---
[INFO] com.acme:demo-service:jar:1.0.0-SNAPSHOT
[INFO] +- com.google.guava:guava:jar:33.1.0-jre:compile
[INFO] |  +- com.google.guava:failureaccess:jar:1.0.2:compile
[INFO] |  \- com.google.code.findbugs:jsr305:jar:3.0.2:compile (optional)
[INFO] +- io.netty:netty-transport-native-epoll:jar:linux-x86_64:4.1.109.Final:runtime
[INFO] +- org.slf4j:slf4j-api:jar:2.0.12
[INFO] \- org.junit.jupiter:junit-jupiter:jar:5.10.2:test
[INFO]    \- org.junit.jupiter:junit-jupiter-api:jar:5.10.2:test
[INFO]       \- org.opentest4j:opentest4j:jar:1.3.0:test
[INFO] ------------------------------------------------------------------------
[INFO] BUILD SUCCESS
[INFO] Finished at: 2026-12-11T08:00:00Z
[INFO] ------------------------------------------------------------------------
`

	nodes := ParseMavenDependencyTree(rawTree, localRepo)
	if len(nodes) != 4 {
		t.Fatalf("len(nodes) = %d, want 4: %+v", len(nodes), nodes)
	}

	// Node 0: guava (5-part, Direct=true, has -sources.jar, 2 transitive children).
	guava := nodes[0]
	if guava.ID != "com.google.guava:guava" || guava.Group != "com.google.guava" || guava.Name != "guava" ||
		guava.Version != "33.1.0-jre" || !guava.Direct || guava.Scope != "compile" {
		t.Errorf("unexpected guava node: %+v", guava)
	}
	wantGuavaJar := filepath.Join(guavaDir, "guava-33.1.0-jre.jar")
	if guava.LocalPath != wantGuavaJar {
		t.Errorf("guava.LocalPath = %q, want %q", guava.LocalPath, wantGuavaJar)
	}
	if guava.SourcesPath != guavaSourcesJar {
		t.Errorf("guava.SourcesPath = %q, want %q", guava.SourcesPath, guavaSourcesJar)
	}
	if len(guava.Children) != 2 {
		t.Fatalf("guava.Children len = %d, want 2", len(guava.Children))
	}
	if guava.Children[0].ID != "com.google.guava:failureaccess" || guava.Children[0].Direct {
		t.Errorf("unexpected guava child[0]: %+v", guava.Children[0])
	}
	if guava.Children[0].SourcesPath != "" {
		t.Errorf("failureaccess SourcesPath = %q, want empty when not on disk", guava.Children[0].SourcesPath)
	}
	if guava.Children[1].ID != "com.google.code.findbugs:jsr305" || guava.Children[1].Version != "3.0.2" || guava.Children[1].Scope != "compile" {
		t.Errorf("unexpected guava child[1] with (optional): %+v", guava.Children[1])
	}

	// Node 1: 6-part coordinate with classifier.
	netty := nodes[1]
	if netty.ID != "io.netty:netty-transport-native-epoll" || netty.Version != "4.1.109.Final" || netty.Scope != "runtime" || !netty.Direct {
		t.Errorf("unexpected 6-part netty node: %+v", netty)
	}
	if netty.LocalPath != nettyClassifiedJar {
		t.Errorf("netty.LocalPath = %q, want %q", netty.LocalPath, nettyClassifiedJar)
	}

	// Node 2: 4-part coordinate (default compile scope).
	slf4j := nodes[2]
	if slf4j.ID != "org.slf4j:slf4j-api" || slf4j.Version != "2.0.12" || slf4j.Scope != "compile" || !slf4j.Direct {
		t.Errorf("unexpected 4-part slf4j node: %+v", slf4j)
	}

	// Node 3: 3-level deep tree under "\- ".
	junit := nodes[3]
	if junit.ID != "org.junit.jupiter:junit-jupiter" || junit.Scope != "test" || !junit.Direct {
		t.Errorf("unexpected junit node: %+v", junit)
	}
	if len(junit.Children) != 1 || junit.Children[0].ID != "org.junit.jupiter:junit-jupiter-api" || junit.Children[0].Direct {
		t.Fatalf("unexpected junit child: %+v", junit.Children)
	}
	if len(junit.Children[0].Children) != 1 || junit.Children[0].Children[0].ID != "org.opentest4j:opentest4j" || junit.Children[0].Children[0].Direct {
		t.Fatalf("unexpected junit grandchild: %+v", junit.Children[0].Children)
	}

	// Must marshal cleanly to JSON.
	if _, err := json.Marshal(nodes); err != nil {
		t.Fatalf("json.Marshal(nodes): %v", err)
	}
}

func TestMavenProviderLoadGraphFallbackAndExternalLibrariesZipFS(t *testing.T) {
	base := t.TempDir()
	projDir := filepath.Join(base, "demo-app")
	localRepo := filepath.Join(base, "m2-repo")
	settingsPath := filepath.Join(base, "settings.xml")

	writeFileForTest(t, settingsPath, fmt.Sprintf(`<settings><localRepository>%s</localRepository></settings>`, localRepo))
	writeFileForTest(t, filepath.Join(projDir, "pom.xml"), `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.acme</groupId>
  <artifactId>demo-app</artifactId>
  <version>1.2.3</version>
  <properties>
    <guava.version>33.1.0-jre</guava.version>
    <slf4j.version>2.0.12</slf4j.version>
  </properties>
  <dependencies>
    <dependency>
      <groupId>com.google.guava</groupId>
      <artifactId>guava</artifactId>
      <version>${guava.version}</version>
    </dependency>
    <dependency>
      <groupId>org.slf4j</groupId>
      <artifactId>slf4j-api</artifactId>
      <version>${slf4j.version}</version>
    </dependency>
  </dependencies>
</project>
`)

	// Populate local .m2 repo with a real -sources.jar for guava (containing a .java source file)
	// and a binary .jar only for slf4j-api.
	guavaRepoDir := filepath.Join(localRepo, "com", "google", "guava", "guava", "33.1.0-jre")
	if err := os.MkdirAll(guavaRepoDir, 0o755); err != nil {
		t.Fatalf("mkdir guavaRepoDir: %v", err)
	}
	guavaBinJar := filepath.Join(guavaRepoDir, "guava-33.1.0-jre.jar")
	guavaSrcJar := filepath.Join(guavaRepoDir, "guava-33.1.0-jre-sources.jar")
	wantJavaSource := []byte("package com.google.common.base;\n\npublic final class Strings {\n    public static boolean isNullOrEmpty(String s) { return s == null || s.isEmpty(); }\n}\n")
	createTestZip(t, guavaBinJar, map[string][]byte{
		"META-INF/MANIFEST.MF":                 []byte("Manifest-Version: 1.0\n"),
		"com/google/common/base/Strings.class": []byte("CAFEBABE"),
	})
	createTestZip(t, guavaSrcJar, map[string][]byte{
		"META-INF/MANIFEST.MF":                []byte("Manifest-Version: 1.0\n"),
		"com/google/common/base/Strings.java": wantJavaSource,
	})

	slf4jRepoDir := filepath.Join(localRepo, "org", "slf4j", "slf4j-api", "2.0.12")
	if err := os.MkdirAll(slf4jRepoDir, 0o755); err != nil {
		t.Fatalf("mkdir slf4jRepoDir: %v", err)
	}
	slf4jBinJar := filepath.Join(slf4jRepoDir, "slf4j-api-2.0.12.jar")
	createTestZip(t, slf4jBinJar, map[string][]byte{
		"META-INF/MANIFEST.MF": []byte("Manifest-Version: 1.0\n"),
	})

	p := NewMavenProvider()
	p.MvnBin = "nonexistent-mvn-binary-for-gode-test"
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"JAVA_HOME":           "/opt/jdk-21",
			"MAVEN_SETTINGS_PATH": settingsPath,
		}
	}

	mods, ok := p.Detect(projDir)
	if !ok || len(mods) != 1 {
		t.Fatalf("Detect = (%+v, %v)", mods, ok)
	}
	mod := mods[0]

	ctx := context.Background()
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("LoadGraph graceful fallback failed: %v", err)
	}
	if graph.Env.Tool != "maven" || graph.Env.Home != "/opt/jdk-21" || graph.Env.CacheDir != filepath.Clean(localRepo) {
		t.Errorf("unexpected ToolchainEnv: %+v", graph.Env)
	}
	if graph.Env.Vars["settings"] != filepath.Clean(settingsPath) {
		t.Errorf("expected settings in Env.Vars, got %+v", graph.Env.Vars)
	}
	if len(graph.Nodes) != 2 {
		t.Fatalf("fallback nodes len = %d, want 2: %+v", len(graph.Nodes), graph.Nodes)
	}
	if graph.Nodes[0].ID != "com.google.guava:guava" || graph.Nodes[0].SourcesPath != guavaSrcJar {
		t.Errorf("unexpected guava fallback node: %+v", graph.Nodes[0])
	}
	if graph.Nodes[1].ID != "org.slf4j:slf4j-api" || graph.Nodes[1].LocalPath != slf4jBinJar || graph.Nodes[1].SourcesPath != "" {
		t.Errorf("unexpected slf4j fallback node: %+v", graph.Nodes[1])
	}

	// ExternalLibraries should wrap both JARs (preferring -sources.jar for guava).
	libs, err := p.ExternalLibraries(ctx, mod)
	if err != nil {
		t.Fatalf("ExternalLibraries: %v", err)
	}
	if len(libs) != 1 {
		t.Fatalf("len(libs) = %d, want 1: %+v", len(libs), libs)
	}
	rootLib := libs[0]
	if rootLib.ProviderID != "maven" || rootLib.Group != "Maven" || rootLib.Label != "Maven Libraries (2)" ||
		rootLib.Kind != "dir" || rootLib.Path != filepath.Clean(localRepo) || !rootLib.ReadOnly {
		t.Errorf("unexpected ExternalLibRoot wrapper: %+v", rootLib)
	}
	if len(rootLib.SubItems) != 2 {
		t.Fatalf("len(SubItems) = %d, want 2: %+v", len(rootLib.SubItems), rootLib.SubItems)
	}

	srcItem := rootLib.SubItems[0]
	if srcItem.ProviderID != "maven" || srcItem.Group != "Maven" ||
		srcItem.Label != "com.google.guava:guava:33.1.0-jre (sources)" ||
		srcItem.Kind != "zip" || srcItem.Path != guavaSrcJar || !srcItem.ReadOnly {
		t.Errorf("unexpected sources SubItem: %+v", srcItem)
	}

	binItem := rootLib.SubItems[1]
	if binItem.Label != "org.slf4j:slf4j-api:2.0.12" || binItem.Kind != "zip" || binItem.Path != slf4jBinJar || !binItem.ReadOnly {
		t.Errorf("unexpected binary SubItem: %+v", binItem)
	}

	// Verify zipfs integration: browse and read a .java file directly from the -sources.jar in memory!
	entries, err := ListZipDir(srcItem.Path, "com/google/common/base")
	if err != nil {
		t.Fatalf("ListZipDir(%s): %v", srcItem.Path, err)
	}
	if len(entries) != 1 || entries[0].Name != "Strings.java" || entries[0].IsDir {
		t.Fatalf("unexpected zip entries: %+v", entries)
	}
	uri := FormatZipURI(srcItem.Path, entries[0].InnerPath)
	gotBytes, err := ReadZipFile(uri)
	if err != nil {
		t.Fatalf("ReadZipFile(%q): %v", uri, err)
	}
	if !bytes.Equal(gotBytes, wantJavaSource) {
		t.Errorf("ReadZipFile content = %q, want %q", gotBytes, wantJavaSource)
	}
}

func TestParseMavenVersionUpdates(t *testing.T) {
	raw := `
[INFO] Scanning for projects...
[INFO] --- versions:2.16.2:display-dependency-updates (default-cli) @ demo-service ---
[INFO] Downloading from central: https://repo.maven.apache.org/maven2/foo/bar.pom
[INFO] The following dependencies in Dependency Management have newer versions:
[INFO]   com.fasterxml.jackson.core:jackson-databind ........ 2.15.2 -> 2.17.1
[INFO]   com.google.guava:guava ....................... 32.1.3-jre -> 33.1.0-jre
[INFO]
[INFO] The following dependencies in Dependencies have newer versions:
[INFO]   com.google.guava:guava ....................... 32.1.3-jre -> 33.1.0-jre
[INFO]   org.apache.httpcomponents.client5:httpclient5 ...
[INFO]                                                           5.2.1 -> 5.3.1
[INFO]   org.example:very-long-artifact-name-no-trailing-dots
[INFO]                                          ... 1.0.0 -> 2.0.0
[INFO]   org.example:wrapped-after-arrow .................. 1.0.0-alpha-1 ->
[INFO]                                                           1.0.0-alpha-2
[INFO]   org.slf4j:slf4j-api .................................. 2.0.9 -> 2.0.13
[INFO]
[INFO] ------------------------------------------------------------------------
[INFO] BUILD SUCCESS
[INFO] ------------------------------------------------------------------------
`

	got := ParseMavenVersionUpdates(raw)
	want := []OutdatedDep{
		{ID: "com.google.guava:guava", Current: "32.1.3-jre", Latest: "33.1.0-jre", Direct: true},
		{ID: "org.apache.httpcomponents.client5:httpclient5", Current: "5.2.1", Latest: "5.3.1", Direct: true},
		{ID: "org.example:very-long-artifact-name-no-trailing-dots", Current: "1.0.0", Latest: "2.0.0", Direct: true},
		{ID: "org.example:wrapped-after-arrow", Current: "1.0.0-alpha-1", Latest: "1.0.0-alpha-2", Direct: true},
		{ID: "org.slf4j:slf4j-api", Current: "2.0.9", Latest: "2.0.13", Direct: true},
		{ID: "com.fasterxml.jackson.core:jackson-databind", Current: "2.15.2", Latest: "2.17.1", Direct: false},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseMavenVersionUpdates mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestMavenProviderActionsAndRunActionCommandBuilding(t *testing.T) {
	dir := t.TempDir()
	writeFileForTest(t, filepath.Join(dir, "pom.xml"), `<project><artifactId>demo</artifactId></project>`)
	writeFileForTest(t, filepath.Join(dir, ".mvn", "maven.config"), "-T 2C -B\n")

	settingsPath := filepath.Join(dir, "settings.xml")
	repoLocal := filepath.Join(dir, "m2")

	p := NewMavenProvider()
	p.MvnBin = "/custom/mvn"
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"JAVA_HOME":           "/opt/jdk-21",
			"MAVEN_SETTINGS_PATH": settingsPath,
			"MAVEN_REPO_LOCAL":    repoLocal,
		}
	}

	mod := ModuleDescriptor{ProviderID: "maven", RootDir: dir, ManifestPath: filepath.Join(dir, "pom.xml")}

	// Verify full Actions catalog.
	actions := p.Actions(mod)
	wantActions := []struct {
		id     string
		group  string
		reload bool
	}{
		{"reload", "sync", true},
		{"sources", "sync", true},
		{"clean", "lifecycle", false},
		{"validate", "lifecycle", false},
		{"compile", "lifecycle", false},
		{"test", "lifecycle", false},
		{"package", "lifecycle", false},
		{"verify", "lifecycle", false},
		{"install", "lifecycle", false},
	}
	if len(actions) != len(wantActions) {
		t.Fatalf("len(Actions) = %d, want %d", len(actions), len(wantActions))
	}
	for i, w := range wantActions {
		a := actions[i]
		if a.ID != w.id || a.Group != w.group || a.NeedsLSPReload != w.reload {
			t.Errorf("actions[%d] = %+v, want {ID:%q Group:%q NeedsLSPReload:%v}", i, a, w.id, w.group, w.reload)
		}
	}

	// Verify buildActionCommand for reload, sources, and lifecycle with all flags.
	bin, args, err := p.buildActionCommand(dir, "reload", ActionOpts{
		Profiles:  []string{"dev", "integration"},
		SkipTests: true,
		Offline:   true,
		ExtraArgs: []string{"-U"},
	})
	if err != nil {
		t.Fatalf("buildActionCommand(reload): %v", err)
	}
	if bin != "/custom/mvn" {
		t.Errorf("bin = %q, want /custom/mvn", bin)
	}
	wantArgs := []string{
		"dependency:resolve", "-B",
		"-T", "2C",
		"-s", settingsPath,
		"-Dmaven.repo.local=" + repoLocal,
		"-Pdev,integration",
		"-DskipTests",
		"-o",
		"-U",
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("reload args =\n  %#v\nwant:\n  %#v", args, wantArgs)
	}

	_, srcArgs, err := p.buildActionCommand(dir, "sources", ActionOpts{})
	if err != nil || len(srcArgs) == 0 || srcArgs[0] != "dependency:sources" {
		t.Errorf("sources args = (%#v, %v), want dependency:sources first", srcArgs, err)
	}

	_, pkgArgs, err := p.buildActionCommand(dir, "package", ActionOpts{SkipTests: true})
	if err != nil || len(pkgArgs) == 0 || pkgArgs[0] != "package" {
		t.Errorf("package args = (%#v, %v), want package first", pkgArgs, err)
	}

	// Unknown action returns ErrInvalidAction.
	if err := p.RunAction(context.Background(), mod, "nonexistent", ActionOpts{}, nil); !errors.Is(err, ErrInvalidAction) {
		t.Errorf("expected ErrInvalidAction, got %v", err)
	}
}

func TestMavenProviderLiveFakeMvnAndInspectClassSkeleton(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake binary test")
	}

	dir := t.TempDir()
	writeFileForTest(t, filepath.Join(dir, "pom.xml"), `<project><groupId>com.acme</groupId><artifactId>live</artifactId><version>1.0.0</version></project>`)
	localRepo := filepath.Join(dir, "m2")

	// Create a fake mvn executable that echoes args, JAVA_HOME, and simulated outputs per goal.
	fakeMvn := filepath.Join(dir, "fake-mvn.sh")
	script := `#!/bin/sh
case "$1" in
  dependency:tree)
    echo "[INFO] com.acme:live:jar:1.0.0"
    echo "[INFO] +- org.slf4j:slf4j-api:jar:2.0.12:compile"
    ;;
  versions:display-dependency-updates)
    echo "[INFO] The following dependencies in Dependencies have newer versions:"
    echo "[INFO]   org.slf4j:slf4j-api ........................ 2.0.12 -> 2.0.16"
    ;;
  *)
    echo "JAVA_HOME=$JAVA_HOME"
    echo "ARGS=$*"
    echo "stderr line" >&2
    ;;
esac
`
	if err := os.WriteFile(fakeMvn, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-mvn: %v", err)
	}

	p := NewMavenProvider()
	p.MvnBin = fakeMvn
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"JAVA_HOME":        "/opt/jdk-21",
			"MAVEN_REPO_LOCAL": localRepo,
		}
	}

	mod := ModuleDescriptor{ProviderID: "maven", RootDir: dir, ManifestPath: filepath.Join(dir, "pom.xml")}
	ctx := context.Background()

	// 1. LoadGraph using live fake mvn.
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if len(graph.Nodes) != 1 || graph.Nodes[0].ID != "org.slf4j:slf4j-api" || graph.Nodes[0].Version != "2.0.12" {
		t.Fatalf("unexpected live LoadGraph nodes: %+v", graph.Nodes)
	}
	if graph.Env.Vars["fallback"] != "" {
		t.Errorf("expected non-fallback live LoadGraph, got vars=%+v", graph.Env.Vars)
	}

	// 2. CheckUpdates using live fake mvn.
	outdated, err := p.CheckUpdates(ctx, mod)
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	if len(outdated) != 1 || outdated[0].ID != "org.slf4j:slf4j-api" || outdated[0].Latest != "2.0.16" {
		t.Fatalf("unexpected CheckUpdates result: %+v", outdated)
	}

	// 3. RunAction streams combined stdout/stderr and forwards flags & JAVA_HOME.
	var out bytes.Buffer
	err = p.RunAction(ctx, mod, "test", ActionOpts{
		Profiles:  []string{"ci"},
		SkipTests: true,
		Offline:   true,
		Env:       map[string]string{"JAVA_HOME": "/opt/jdk-22"},
	}, &out)
	if err != nil {
		t.Fatalf("RunAction(test): %v", err)
	}
	output := out.String()
	for _, want := range []string{"JAVA_HOME=/opt/jdk-22", "test -B", "-Dmaven.repo.local=" + localRepo, "-Pci", "-DskipTests", "-o", "stderr line"} {
		if !strings.Contains(output, want) {
			t.Errorf("RunAction output missing %q:\n%s", want, output)
		}
	}

	// 4. InspectClassSkeleton happy path + flag-injection validation.
	fakeJavap := filepath.Join(dir, "fake-javap.sh")
	javapScript := `#!/bin/sh
echo "Compiled from \"Strings.java\""
echo "public final class $4 {"
echo "  public static boolean isNullOrEmpty(java.lang.String);"
echo "}"
`
	if err := os.WriteFile(fakeJavap, []byte(javapScript), 0o755); err != nil {
		t.Fatalf("write fake-javap: %v", err)
	}

	p.JavapBin = fakeJavap
	skel, err := p.InspectClassSkeleton(ctx, filepath.Join(dir, "guava.jar"), "com.google.common.base.Strings")
	if err != nil {
		t.Fatalf("InspectClassSkeleton: %v", err)
	}
	if !strings.Contains(skel, "public final class com.google.common.base.Strings") {
		t.Errorf("unexpected skeleton output:\n%s", skel)
	}

	// Reject flag injection and malformed inputs.
	badInputs := [][3]string{
		{"-v", "/tmp/a.jar", "com.acme.App"},
		{fakeJavap, "-help", "com.acme.App"},
		{fakeJavap, "", "com.acme.App"},
		{fakeJavap, "/tmp/a.jar", ""},
		{fakeJavap, "/tmp/a.jar", "-verbose"},
		{fakeJavap, "/tmp/a.jar", "com.acme App"},
		{fakeJavap, "/tmp/a.jar", "../Secret"},
	}
	for _, tc := range badInputs {
		if _, err := InspectClassSkeleton(ctx, tc[0], tc[1], tc[2]); err == nil {
			t.Errorf("InspectClassSkeleton(%q, %q, %q) unexpectedly succeeded", tc[0], tc[1], tc[2])
		}
	}
}

func TestParseMavenDependencyTreeMultiModuleDeduplication(t *testing.T) {
	localRepo := t.TempDir()
	rawReactor := `
[INFO] --- dependency:3.6.1:tree (default-cli) @ acme-parent ---
[INFO] com.acme:acme-parent:pom:1.0.0
[INFO]
[INFO] --- dependency:3.6.1:tree (default-cli) @ acme-core ---
[INFO] com.acme:acme-core:jar:1.0.0
[INFO] +- com.google.guava:guava:jar:33.1.0-jre:compile
[INFO] |  +- com.google.guava:failureaccess:jar:1.0.2:compile
[INFO] |  \- com.google.code.findbugs:jsr305:jar:3.0.2:compile
[INFO] +- org.slf4j:slf4j-api:jar:2.0.12:compile
[INFO] \- org.junit.jupiter:junit-jupiter:jar:5.10.2:test
[INFO]
[INFO] --- dependency:3.6.1:tree (default-cli) @ acme-web ---
[INFO] com.acme:acme-web:jar:1.0.0
[INFO] +- com.google.guava:guava:jar:33.1.0-jre:compile
[INFO] |  +- com.google.guava:failureaccess:jar:1.0.2:compile
[INFO] |  +- com.google.code.findbugs:jsr305:jar:3.0.2:compile
[INFO] |  \- org.checkerframework:checker-qual:jar:3.42.0:compile
[INFO] +- org.slf4j:slf4j-api:jar:2.0.12:compile
[INFO] +- org.slf4j:slf4j-api:jar:2.0.12:test
[INFO] \- org.springframework:spring-core:jar:6.2.1:compile
[INFO]
[INFO] --- dependency:3.6.1:tree (default-cli) @ acme-cli ---
[INFO] com.acme:acme-cli:jar:1.0.0
[INFO] +- com.google.guava:guava:jar:33.1.0-jre:compile
[INFO] \- org.slf4j:slf4j-api:jar:2.0.12:compile
`

	nodes := ParseMavenDependencyTree(rawReactor, localRepo)
	// Expect 5 unique depth-1 dependencies:
	// 1. guava (compile)
	// 2. slf4j-api (compile)
	// 3. junit-jupiter (test)
	// 4. slf4j-api (test)
	// 5. spring-core (compile)
	if len(nodes) != 5 {
		t.Fatalf("len(nodes) = %d, want 5 deduplicated roots: %+v", len(nodes), nodes)
	}

	wantOrder := []struct {
		id    string
		scope string
	}{
		{"com.google.guava:guava", "compile"},
		{"org.slf4j:slf4j-api", "compile"},
		{"org.junit.jupiter:junit-jupiter", "test"},
		{"org.slf4j:slf4j-api", "test"},
		{"org.springframework:spring-core", "compile"},
	}
	for i, w := range wantOrder {
		if nodes[i].ID != w.id || nodes[i].Scope != w.scope || !nodes[i].Direct {
			t.Errorf("nodes[%d] = (ID=%q Scope=%q Direct=%v), want (%q, %q, true)",
				i, nodes[i].ID, nodes[i].Scope, nodes[i].Direct, w.id, w.scope)
		}
	}

	// Guava transitive children must also be deduplicated and merged cleanly (3 unique children).
	guava := nodes[0]
	if len(guava.Children) != 3 {
		t.Fatalf("guava.Children len = %d, want 3 (failureaccess, jsr305, checker-qual): %+v", len(guava.Children), guava.Children)
	}
	wantChildren := []string{
		"com.google.guava:failureaccess",
		"com.google.code.findbugs:jsr305",
		"org.checkerframework:checker-qual",
	}
	for i, wantID := range wantChildren {
		if guava.Children[i].ID != wantID {
			t.Errorf("guava.Children[%d].ID = %q, want %q", i, guava.Children[i].ID, wantID)
		}
	}

	if _, err := json.Marshal(nodes); err != nil {
		t.Fatalf("json.Marshal(nodes): %v", err)
	}
}
