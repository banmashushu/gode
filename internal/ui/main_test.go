package ui

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	if err := pinHostToolEnv(); err != nil {
		fmt.Fprintf(os.Stderr, "pin host tool environment: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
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
