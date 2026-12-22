package ui

import (
	"strings"
	"testing"

	"gode/internal/theme"
)

func TestStatusBarGoplsWorkspaceLoadFailure(t *testing.T) {
	t.Parallel()
	p := theme.Resolve(theme.Dark, true)
	const reason = "packages.Load error: go: cannot find main module"
	for _, progress := range []string{"Error loading workspace", "Error loading workspace: " + reason} {
		got := lspStatusIndicator(p, "gopls", "ready", progress)
		if got.busy || got.dot != p.Error {
			t.Errorf("persistent error should show a red dot without animation: %+v", got)
		}
		if got.label == "gopls" || strings.Contains(got.tip, "ready") || !strings.Contains(got.tip, progress) {
			t.Errorf("expected a failure label and the original error in the tooltip: %+v", got)
		}
	}

	// Once gopls ends the error notification, indexing and ready indicators resume.
	loading := lspStatusIndicator(p, "gopls", "ready", "Setting up workspace: Loading packages...")
	if !loading.busy {
		t.Errorf("expected animation during actual package loading: %+v", loading)
	}
	ready := lspStatusIndicator(p, "gopls", "ready", "")
	if ready.busy || ready.dot != p.Success || ready.label != "gopls" {
		t.Errorf("expected recovery to the normal ready indicator: %+v", ready)
	}
}

func TestStatusBarLSPActivity(t *testing.T) {
	t.Parallel()
	p := theme.Resolve(theme.Light, false)
	for _, tc := range []struct {
		status, progress string
		busy, failed     bool
	}{
		{"starting", "", true, false},
		{"indexing", "", true, false},
		{"ready (-mod=readonly)", "Indexing: errors.go", true, false},
		{"ready", "Loading packages: error handling", true, false},
		{"error: workspace load failed", "Loading packages...", false, true},
		{"unavailable: start gopls: permission denied", "", false, true},
		{"disconnected", "", false, true},
	} {
		got := lspStatusIndicator(p, "gopls", tc.status, tc.progress)
		if got.busy != tc.busy || (got.dot == p.Error) != tc.failed {
			t.Errorf("status %q progress %q: got %+v, want busy=%v failed=%v", tc.status, tc.progress, got, tc.busy, tc.failed)
		}
	}
}

func TestStatusBarGoplsShowMessageFailure(t *testing.T) {
	defer SetUILocale(UILocale())
	SetUILocale("en")
	p := theme.Resolve(theme.Light, false)
	const status = "error: workspace load failed"
	got := lspStatusIndicator(p, "gopls (-tags=wireinject)", status, "Loading packages...")
	if got.busy || got.dot != p.Error || !strings.Contains(got.label, "Load failed") || !strings.Contains(got.tip, status) {
		t.Fatalf("workspace failure should override stale progress: %+v", got)
	}
}
