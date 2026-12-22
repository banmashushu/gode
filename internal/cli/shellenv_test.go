package cli

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseMarkedShellEnv(t *testing.T) {
	rawNul := []byte("welcome to zsh!\n" + shellEnvBeginMarker +
		"PATH=/Users/dev/.g/go/bin:/opt/homebrew/bin:/usr/bin\x00" +
		"GOPATH=/Users/dev/go_path\x00" +
		"GOROOT=/Users/dev/.g/go\x00" +
		"GOPRIVATE=github.com/acme/private\x00" +
		shellEnvEndMarker + "\ngoodbye\n")

	got := parseMarkedShellEnv(rawNul, true)
	if got["GOPATH"] != "/Users/dev/go_path" {
		t.Fatalf("GOPATH = %q, want /Users/dev/go_path", got["GOPATH"])
	}
	if got["GOROOT"] != "/Users/dev/.g/go" {
		t.Fatalf("GOROOT = %q, want /Users/dev/.g/go", got["GOROOT"])
	}
	if got["GOPRIVATE"] != "github.com/acme/private" {
		t.Fatalf("GOPRIVATE = %q, want github.com/acme/private", got["GOPRIVATE"])
	}
	if !strings.Contains(got["PATH"], "/Users/dev/.g/go/bin") {
		t.Fatalf("PATH = %q, missing ~/.g/go/bin", got["PATH"])
	}

	rawLines := []byte("banner\n" + shellEnvBeginMarker +
		"PATH=/opt/homebrew/bin:/usr/bin\n" +
		"JAVA_HOME=/opt/jdk\n" +
		shellEnvEndMarker)
	gotLines := parseMarkedShellEnv(rawLines, false)
	if gotLines["JAVA_HOME"] != "/opt/jdk" {
		t.Fatalf("JAVA_HOME = %q, want /opt/jdk", gotLines["JAVA_HOME"])
	}
}

func TestShouldHydrateShellEnv(t *testing.T) {
	if runtime.GOOS == "darwin" {
		if !shouldHydrateShellEnv("/opt/homebrew/bin:/usr/bin", "application.dev.gode.ide.123", "") {
			t.Fatalf("expected LaunchServices app bundle to hydrate shell env")
		}
	}
	if !shouldHydrateShellEnv("/usr/bin:/bin:/usr/sbin:/sbin", "", "") {
		t.Fatalf("expected minimal launchd PATH to hydrate shell env")
	}
	if shouldHydrateShellEnv("/Users/dev/.g/go/bin:/opt/homebrew/bin:/usr/bin:/bin", "", "xterm-256color") {
		t.Fatalf("expected already-configured terminal PATH to skip hydration")
	}
}

func TestApplyCapturedShellEnv(t *testing.T) {
	env := map[string]string{
		"PATH":             "/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME":             "/Users/dev",
		"XPC_SERVICE_NAME": "application.dev.gode.ide.123",
		"GODE_CUSTOM":      "keep-me",
	}
	captured := map[string]string{
		"PATH":        "/Users/dev/.g/go/bin:/Users/dev/go_path/bin:/usr/bin",
		"GOPATH":      "/Users/dev/go_path",
		"GOROOT":      "/Users/dev/.g/go",
		"GOPRIVATE":   "github.com/acme/*",
		"PWD":         "/tmp/should-not-import",
		"SHLVL":       "2",
		"HOME":        "/tmp/should-not-overwrite",
		"GODE_CUSTOM": "overwrite-attempt",
	}

	applyCapturedShellEnv(
		captured,
		env["PATH"],
		func(k string) string { return env[k] },
		func(k, v string) error { env[k] = v; return nil },
	)

	if env["GOPATH"] != "/Users/dev/go_path" {
		t.Fatalf("expected GOPATH imported, got %q", env["GOPATH"])
	}
	if env["GOROOT"] != "/Users/dev/.g/go" {
		t.Fatalf("expected GOROOT imported, got %q", env["GOROOT"])
	}
	if env["GOPRIVATE"] != "github.com/acme/*" {
		t.Fatalf("expected GOPRIVATE imported, got %q", env["GOPRIVATE"])
	}
	if env["PWD"] != "" || env["SHLVL"] != "" {
		t.Fatalf("transient shell vars leaked into env: PWD=%q SHLVL=%q", env["PWD"], env["SHLVL"])
	}
	if env["HOME"] != "/Users/dev" || env["GODE_CUSTOM"] != "keep-me" {
		t.Fatalf("existing process vars were overwritten: HOME=%q GODE_CUSTOM=%q", env["HOME"], env["GODE_CUSTOM"])
	}
	parts := filepath.SplitList(env["PATH"])
	if len(parts) < 3 || parts[0] != "/Users/dev/.g/go/bin" {
		t.Fatalf("expected merged PATH to prioritize login shell PATH, got %q", env["PATH"])
	}
	seen := map[string]bool{}
	for _, p := range parts {
		if seen[p] {
			t.Fatalf("duplicate entry %q in merged PATH %q", p, env["PATH"])
		}
		seen[p] = true
	}
}

func TestRunShellEnvProbeDoesNotHangOnLeakedBackgroundChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell env probe test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	got := runShellEnvProbe(ctx, "/bin/sh", "-c", "sleep 30 & printf 'GODE_PROBE_OK=yes\\n'", false)
	elapsed := time.Since(start)
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("runShellEnvProbe hung on leaked background child: took %v", elapsed)
	}
	if got["GODE_PROBE_OK"] != "yes" {
		t.Fatalf("expected captured env value GODE_PROBE_OK=yes, got %#v", got)
	}
}

func TestRunShellEnvProbeWithStatusDistinguishesTimeoutFromFastFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell env probe test")
	}
	fastCtx, fastCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer fastCancel()
	parsed, timedOut := runShellEnvProbeWithStatus(fastCtx, "/bin/sh", "-c", "false", true)
	if len(parsed) != 0 || timedOut {
		t.Fatalf("fast failure probe: parsed=%v timedOut=%v, want empty and timedOut=false", parsed, timedOut)
	}

	slowCtx, slowCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer slowCancel()
	parsedSlow, timedOutSlow := runShellEnvProbeWithStatus(slowCtx, "/bin/sh", "-c", "sleep 5", true)
	if len(parsedSlow) != 0 || !timedOutSlow {
		t.Fatalf("slow probe: parsed=%v timedOut=%v, want empty and timedOut=true", parsedSlow, timedOutSlow)
	}
}

func TestMergeDeveloperPathIncludesVersionManagedGoDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX HOME-based developer PATH test")
	}
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("GOROOT", "")
	t.Setenv("GOPATH", "")

	sdkOld := filepath.Join(fakeHome, "sdk", "go1.24.2", "bin")
	sdkNew := filepath.Join(fakeHome, "sdk", "go1.24.11", "bin")
	miseShims := filepath.Join(fakeHome, ".local", "share", "mise", "shims")
	goenvShims := filepath.Join(fakeHome, ".goenv", "shims")
	for _, d := range []string{sdkOld, sdkNew, miseShims, goenvShims} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	merged := mergeDeveloperPath("", "/usr/bin:/bin")
	parts := filepath.SplitList(merged)
	for _, want := range []string{miseShims, goenvShims, sdkNew, sdkOld} {
		if !slices.Contains(parts, want) {
			t.Fatalf("expected %q in merged PATH %q", want, merged)
		}
	}
	if slices.Index(parts, sdkNew) > slices.Index(parts, sdkOld) {
		t.Fatalf("expected newer Go SDK %q before %q in PATH %q", sdkNew, sdkOld, merged)
	}

	// Verify applyCapturedShellEnv also appends captured GOROOT/bin when it exists on disk.
	capGoroot := filepath.Join(fakeHome, "custom-goroot")
	capGorootBin := filepath.Join(capGoroot, "bin")
	if err := os.MkdirAll(capGorootBin, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", capGorootBin, err)
	}
	env := map[string]string{"PATH": "/usr/bin:/bin"}
	applyCapturedShellEnv(
		map[string]string{"GOROOT": capGoroot},
		env["PATH"],
		func(k string) string { return env[k] },
		func(k, v string) error { env[k] = v; return nil },
	)
	if !slices.Contains(filepath.SplitList(env["PATH"]), capGorootBin) {
		t.Fatalf("expected captured GOROOT/bin %q in PATH %q", capGorootBin, env["PATH"])
	}
}
