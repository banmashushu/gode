package main

import (
	"os/exec"
	"testing"
)

// MyGo replaces the whole CFBundleDocumentTypes key. Keep the macOS override
// in sync when a portable file association is added or renamed.
func TestFinderDocumentTypesMatchManifest(t *testing.T) {
	out, err := exec.Command("python3", "scripts/sync-macos-document-types.py", "--check").CombinedOutput()
	if err != nil {
		t.Fatalf("check Finder document types: %v\n%s", err, out)
	}
}
