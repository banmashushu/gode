//go:build !windows

package dap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gode/internal/dap/daptest"
)

// processesMentioning lists running processes whose command line contains s.
func processesMentioning(t *testing.T, s string) []string {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-ww", "-o", "args=").Output()
	if err != nil {
		t.Fatalf("list build processes: %v", err)
	}
	var hits []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, s) {
			hits = append(hits, strings.TrimSpace(line))
		}
	}
	return hits
}

// TestCancelDuringBuildLeavesNoOrphansOrTempFiles: cancelling a launch while dlv is
// still compiling must take dlv's `go build` down with it; an orphaned build would
// otherwise write the gode-dlv-* binary after the session already cleaned up.
func TestCancelDuringBuildLeavesNoOrphansOrTempFiles(t *testing.T) {
	requireDlv(t)
	const module = "example.com/slowbuild"
	dir := writeModule(t, map[string]string{
		"go.mod":  "module " + module + "\n\ngo 1.24\n",
		"main.go": "package main\nfunc main() {}\n",
	})
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	marker := tmp + string(filepath.Separator)
	var client *Client
	canceledBuild := false
	t.Cleanup(func() {
		if client != nil {
			_ = client.Close()
		}
	})
	err := daptest.DuringBuild(t, dir, module, func(ctx context.Context, flags string) error {
		var err error
		client, err = Start(ctx, dir, LaunchConfig{Mode: "debug", Program: ".", BuildFlags: flags}, nil, nil)
		return err
	}, func(cancel context.CancelFunc) {
		canceledBuild = true
		if len(processesMentioning(t, marker)) == 0 {
			t.Error("expected a live build process before cancellation")
		}
		cancel()
	})
	if !canceledBuild || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during build: got %v, want context.Canceled", err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		procs := processesMentioning(t, marker)
		if len(procs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled launch left build processes running:\n%s", strings.Join(procs, "\n"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	entries, _ := os.ReadDir(tmp)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "gode-dlv-") {
			t.Fatalf("cancelled launch leaked temp entry %s", ent.Name())
		}
	}
}
