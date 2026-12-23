package ui

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	if err := pinHostToolEnv(); err != nil {
		fmt.Fprintf(os.Stderr, "pin host tool environment: %v\n", err)
		return 1
	}
	cleanup, err := isolateHome()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate home directory: %v\n", err)
		return 1
	}
	defer cleanup()
	return m.Run()
}

// isolateHome gives the tests an empty home directory. Gode keeps settings,
// sessions and plugins under the real one, so a test that saves to the default
// location would wipe the theme and plugin logins of whoever runs it.
func isolateHome() (cleanup func(), err error) {
	if homeIsTemporary() {
		return func() {}, nil // started by a test as a plugin or agent
	}
	cacheDir, cacheErr := os.UserCacheDir()
	home, err := os.MkdirTemp("", "gode-ui-home-")
	if err != nil {
		return nil, err
	}
	cleanup = func() { _ = os.RemoveAll(home) }
	vars := map[string]string{
		"HOME": home, "USERPROFILE": home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
	}
	for name, value := range vars {
		if err := os.Setenv(name, value); err != nil {
			cleanup()
			return nil, err
		}
	}
	// Caches hold nothing personal and are slow to fill again: gopls indexes
	// and the terminal library, which is downloaded when missing.
	if cacheErr == nil {
		if err := keepCacheDir(home, cacheDir); err != nil {
			cleanup()
			return nil, err
		}
	}
	return cleanup, nil
}

func homeIsTemporary() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(os.TempDir(), home)
	return err == nil && filepath.IsLocal(rel)
}

func keepCacheDir(home, cacheDir string) error {
	switch runtime.GOOS {
	case "windows":
		return nil // found through LocalAppData, not the home directory
	case "darwin":
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return err
		}
		if err := os.Mkdir(filepath.Join(home, "Library"), 0o755); err != nil {
			return err
		}
		return os.Symlink(cacheDir, filepath.Join(home, "Library", "Caches"))
	default:
		return os.Setenv("XDG_CACHE_HOME", cacheDir)
	}
}

// pinHostToolEnv keeps go and git behaving the same for tests that point HOME
// at a temp dir. The default build cache lives under HOME, so without this
// every nested `go test` recompiles the standard library, and git falls back to
// the machine-wide config, which on Windows rewrites checkouts to CRLF.
//
// The paths are worked out here rather than read from `go env` because tests
// also start this binary as a plugin, where running go would write telemetry
// into a HOME that is about to be deleted.
func pinHostToolEnv() error {
	vars := map[string]string{"GIT_CONFIG_NOSYSTEM": "1"}
	if dir, err := os.UserCacheDir(); err == nil {
		vars["GOCACHE"] = filepath.Join(dir, "go-build")
	}
	if paths := filepath.SplitList(build.Default.GOPATH); len(paths) > 0 {
		vars["GOMODCACHE"] = filepath.Join(paths[0], "pkg", "mod")
	}
	for name, value := range vars {
		if os.Getenv(name) != "" {
			continue
		}
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
	}
	return nil
}
