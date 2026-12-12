package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func assertRunConfigsEqual(t *testing.T, got, want []RunConfig) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len(configs) = %d, want %d\ngot:  %+v\nwant: %+v", len(got), len(want), got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Name != w.Name ||
			g.Kind != w.Kind ||
			g.EffectiveKind() != "command" ||
			g.Command != w.Command ||
			!slices.Equal(g.CommandArgs, w.CommandArgs) ||
			g.Args != w.Args ||
			g.AutoDetected != w.AutoDetected {
			t.Errorf("config[%d] mismatch:\ngot:  %+v\nwant: %+v", i, g, w)
		}
	}
}

func expectedMavenWrapper() (filename, cmd string) {
	if runtime.GOOS == "windows" {
		return "mvnw.cmd", "mvnw.cmd"
	}
	return "mvnw", "./mvnw"
}

func expectedGradleWrapper() (filename, cmd string) {
	if runtime.GOOS == "windows" {
		return "gradlew.bat", "gradlew.bat"
	}
	return "gradlew", "./gradlew"
}

func TestDetectMavenRunConfigs(t *testing.T) {
	wrapperFile, wrapperCmd := expectedMavenWrapper()

	plainPOM := `<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.example</groupId>
  <artifactId>demo</artifactId>
  <version>1.0.0</version>
</project>`

	springPluginPOM := `<project>
  <build>
    <plugins>
      <plugin>
        <groupId>org.springframework.boot</groupId>
        <artifactId>spring-boot-maven-plugin</artifactId>
      </plugin>
    </plugins>
  </build>
</project>`

	springStarterPOM := `<project>
  <dependencies>
    <dependency>
      <groupId>org.springframework.boot</groupId>
      <artifactId>spring-boot-starter-web</artifactId>
    </dependency>
  </dependencies>
</project>`

	cases := []struct {
		name           string
		pom            string
		withWrapper    bool
		wantCmd        string
		wantSpringBoot bool
	}{
		{
			name:           "plain without wrapper",
			pom:            plainPOM,
			withWrapper:    false,
			wantCmd:        "mvn",
			wantSpringBoot: false,
		},
		{
			name:           "plain with wrapper",
			pom:            plainPOM,
			withWrapper:    true,
			wantCmd:        wrapperCmd,
			wantSpringBoot: false,
		},
		{
			name:           "spring boot plugin with wrapper",
			pom:            springPluginPOM,
			withWrapper:    true,
			wantCmd:        wrapperCmd,
			wantSpringBoot: true,
		},
		{
			name:           "spring boot starter without wrapper",
			pom:            springStarterPOM,
			withWrapper:    false,
			wantCmd:        "mvn",
			wantSpringBoot: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "pom.xml"), tc.pom)
			if tc.withWrapper {
				writeTestFile(t, filepath.Join(root, wrapperFile), "#!/bin/sh\n")
			}

			got := DetectProjectRunConfigs(root)

			var want []RunConfig
			if tc.wantSpringBoot {
				want = append(want, RunConfig{
					Name:         "Maven: Spring Boot Run",
					Kind:         "command",
					Command:      tc.wantCmd,
					CommandArgs:  []string{"spring-boot:run"},
					Args:         "spring-boot:run",
					AutoDetected: true,
				})
			}
			want = append(want,
				RunConfig{Name: "Maven: Test", Kind: "command", Command: tc.wantCmd, CommandArgs: []string{"test"}, Args: "test", AutoDetected: true},
				RunConfig{Name: "Maven: Clean Package", Kind: "command", Command: tc.wantCmd, CommandArgs: []string{"clean", "package", "-DskipTests"}, Args: "clean package -DskipTests", AutoDetected: true},
				RunConfig{Name: "Maven: Clean Compile", Kind: "command", Command: tc.wantCmd, CommandArgs: []string{"clean", "compile"}, Args: "clean compile", AutoDetected: true},
			)

			assertRunConfigsEqual(t, got, want)

			if tc.wantSpringBoot {
				if shell := got[0].ShellCommand(); shell != tc.wantCmd+" spring-boot:run" {
					t.Errorf("ShellCommand() = %q, want %q", shell, tc.wantCmd+" spring-boot:run")
				}
			}
			pkgIdx := 1
			if tc.wantSpringBoot {
				pkgIdx = 2
			}
			if shell := got[pkgIdx].ShellCommand(); shell != tc.wantCmd+" clean package -DskipTests" {
				t.Errorf("ShellCommand() = %q, want %q", shell, tc.wantCmd+" clean package -DskipTests")
			}
		})
	}
}

func TestDetectGradleRunConfigs(t *testing.T) {
	wrapperFile, wrapperCmd := expectedGradleWrapper()

	plainGroovy := `plugins {
    id 'java'
}
`
	springGroovy := `plugins {
    id 'java'
    id 'org.springframework.boot' version '3.3.0'
}
`
	plainKotlin := `plugins {
    java
}
`
	springKotlinPlugin := `plugins {
    java
    id("org.springframework.boot") version "3.3.0"
}
`
	springKotlinBootRun := `plugins {
    java
}
tasks.named("bootRun") {
    args("--spring.profiles.active=dev")
}
`

	cases := []struct {
		name           string
		files          map[string]string
		withWrapper    bool
		wantCmd        string
		wantSpringBoot bool
	}{
		{
			name:           "groovy dsl plain without wrapper",
			files:          map[string]string{"build.gradle": plainGroovy},
			withWrapper:    false,
			wantCmd:        "gradle",
			wantSpringBoot: false,
		},
		{
			name:           "groovy dsl plain with wrapper",
			files:          map[string]string{"build.gradle": plainGroovy},
			withWrapper:    true,
			wantCmd:        wrapperCmd,
			wantSpringBoot: false,
		},
		{
			name:           "groovy dsl spring boot with wrapper",
			files:          map[string]string{"build.gradle": springGroovy},
			withWrapper:    true,
			wantCmd:        wrapperCmd,
			wantSpringBoot: true,
		},
		{
			name:           "kotlin dsl plain without wrapper",
			files:          map[string]string{"build.gradle.kts": plainKotlin},
			withWrapper:    false,
			wantCmd:        "gradle",
			wantSpringBoot: false,
		},
		{
			name:           "kotlin dsl spring boot plugin with wrapper",
			files:          map[string]string{"build.gradle.kts": springKotlinPlugin},
			withWrapper:    true,
			wantCmd:        wrapperCmd,
			wantSpringBoot: true,
		},
		{
			name:           "kotlin dsl bootRun task without wrapper",
			files:          map[string]string{"build.gradle.kts": springKotlinBootRun},
			withWrapper:    false,
			wantCmd:        "gradle",
			wantSpringBoot: true,
		},
		{
			name:           "settings.gradle multi-project root with wrapper",
			files:          map[string]string{"settings.gradle": "rootProject.name = 'multi'\n"},
			withWrapper:    true,
			wantCmd:        wrapperCmd,
			wantSpringBoot: false,
		},
		{
			name:           "settings.gradle.kts multi-project root without wrapper",
			files:          map[string]string{"settings.gradle.kts": "rootProject.name = \"multi\"\n"},
			withWrapper:    false,
			wantCmd:        "gradle",
			wantSpringBoot: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tc.files {
				writeTestFile(t, filepath.Join(root, name), content)
			}
			if tc.withWrapper {
				writeTestFile(t, filepath.Join(root, wrapperFile), "#!/bin/sh\n")
			}

			got := DetectProjectRunConfigs(root)

			var want []RunConfig
			if tc.wantSpringBoot {
				want = append(want, RunConfig{
					Name:         "Gradle: bootRun",
					Kind:         "command",
					Command:      tc.wantCmd,
					CommandArgs:  []string{"bootRun"},
					Args:         "bootRun",
					AutoDetected: true,
				})
			}
			want = append(want,
				RunConfig{Name: "Gradle: Test", Kind: "command", Command: tc.wantCmd, CommandArgs: []string{"test"}, Args: "test", AutoDetected: true},
				RunConfig{Name: "Gradle: Build", Kind: "command", Command: tc.wantCmd, CommandArgs: []string{"build"}, Args: "build", AutoDetected: true},
				RunConfig{Name: "Gradle: Clean Build", Kind: "command", Command: tc.wantCmd, CommandArgs: []string{"clean", "build"}, Args: "clean build", AutoDetected: true},
			)

			assertRunConfigsEqual(t, got, want)

			if tc.wantSpringBoot {
				if shell := got[0].ShellCommand(); shell != tc.wantCmd+" bootRun" {
					t.Errorf("ShellCommand() = %q, want %q", shell, tc.wantCmd+" bootRun")
				}
			}
			cleanIdx := 2
			if tc.wantSpringBoot {
				cleanIdx = 3
			}
			if shell := got[cleanIdx].ShellCommand(); shell != tc.wantCmd+" clean build" {
				t.Errorf("ShellCommand() = %q, want %q", shell, tc.wantCmd+" clean build")
			}
		})
	}
}

func TestJavaWrapperCommandSelection(t *testing.T) {
	t.Run("maven wrapper selection by OS", func(t *testing.T) {
		root := t.TempDir()
		if got := mavenCommand(root, "darwin"); got != "mvn" {
			t.Fatalf("mavenCommand(no wrapper, darwin) = %q, want mvn", got)
		}
		if got := mavenCommand(root, "windows"); got != "mvn" {
			t.Fatalf("mavenCommand(no wrapper, windows) = %q, want mvn", got)
		}

		writeTestFile(t, filepath.Join(root, "mvnw"), "#!/bin/sh\n")
		if got := mavenCommand(root, "darwin"); got != "./mvnw" {
			t.Fatalf("mavenCommand(mvnw, darwin) = %q, want ./mvnw", got)
		}
		if got := mavenCommand(root, "linux"); got != "./mvnw" {
			t.Fatalf("mavenCommand(mvnw, linux) = %q, want ./mvnw", got)
		}
		if got := mavenCommand(root, "windows"); got != "mvn" {
			t.Fatalf("mavenCommand(only mvnw, windows) = %q, want mvn", got)
		}

		writeTestFile(t, filepath.Join(root, "mvnw.cmd"), "@echo off\r\n")
		if got := mavenCommand(root, "windows"); got != "mvnw.cmd" {
			t.Fatalf("mavenCommand(mvnw.cmd, windows) = %q, want mvnw.cmd", got)
		}
	})

	t.Run("gradle wrapper selection by OS", func(t *testing.T) {
		root := t.TempDir()
		if got := gradleCommand(root, "linux"); got != "gradle" {
			t.Fatalf("gradleCommand(no wrapper, linux) = %q, want gradle", got)
		}
		if got := gradleCommand(root, "windows"); got != "gradle" {
			t.Fatalf("gradleCommand(no wrapper, windows) = %q, want gradle", got)
		}

		writeTestFile(t, filepath.Join(root, "gradlew"), "#!/bin/sh\n")
		if got := gradleCommand(root, "darwin"); got != "./gradlew" {
			t.Fatalf("gradleCommand(gradlew, darwin) = %q, want ./gradlew", got)
		}
		if got := gradleCommand(root, "linux"); got != "./gradlew" {
			t.Fatalf("gradleCommand(gradlew, linux) = %q, want ./gradlew", got)
		}
		if got := gradleCommand(root, "windows"); got != "gradle" {
			t.Fatalf("gradleCommand(only gradlew, windows) = %q, want gradle", got)
		}

		writeTestFile(t, filepath.Join(root, "gradlew.bat"), "@echo off\r\n")
		if got := gradleCommand(root, "windows"); got != "gradlew.bat" {
			t.Fatalf("gradleCommand(gradlew.bat, windows) = %q, want gradlew.bat", got)
		}
	})
}

func TestDetectJavaRunConfigsIgnoresNonFiles(t *testing.T) {
	root := t.TempDir()
	for _, dirName := range []string{"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"} {
		if err := os.Mkdir(filepath.Join(root, dirName), 0o755); err != nil {
			t.Fatalf("Mkdir(%s): %v", dirName, err)
		}
	}
	if got := DetectProjectRunConfigs(root); len(got) != 0 {
		t.Fatalf("expected no configs for directory-named manifests, got %+v", got)
	}
}
