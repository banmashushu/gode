package deps

import (
	"path/filepath"
	"testing"
)

func TestGradleFindCachedArtifactTraversalProtection(t *testing.T) {
	base := t.TempDir()
	cacheFilesDir := filepath.Join(base, "caches", "modules-2", "files-2.1")

	// Legitimate cached artifact inside files-2.1.
	validJar := filepath.Join(cacheFilesDir, "org.slf4j", "slf4j-api", "2.0.12", "hash1", "slf4j-api-2.0.12.jar")
	validSources := filepath.Join(cacheFilesDir, "org.slf4j", "slf4j-api", "2.0.12", "hash2", "slf4j-api-2.0.12-sources.jar")
	multiWriteFile(t, validJar, "jar")
	multiWriteFile(t, validSources, "sources")

	// Decoy JAR outside files-2.1 positioned where a traversal payload would land.
	decoyJar := filepath.Join(base, "caches", "evil", "1.0", "hash0", "evil-1.0.jar")
	multiWriteFile(t, decoyJar, "decoy")

	gotLocal, gotSources := gradleFindCachedArtifact(cacheFilesDir, "org.slf4j", "slf4j-api", "2.0.12")
	if gotLocal != validJar || gotSources != validSources {
		t.Fatalf("valid lookup = (%q, %q), want (%q, %q)", gotLocal, gotSources, validJar, validSources)
	}

	badCoords := [][3]string{
		{"..", "evil", "1.0"},
		{"../../caches", "evil", "1.0"},
		{"..", "..", "evil"},
		{"org.slf4j", "..", "2.0.12"},
		{"org.slf4j", "slf4j-api", ".."},
		{".", "slf4j-api", "2.0.12"},
		{"org.slf4j", ".", "2.0.12"},
		{"org.slf4j", "slf4j-api", "."},
		{"org/slf4j", "slf4j-api", "2.0.12"},
		{`org\slf4j`, "slf4j-api", "2.0.12"},
		{"org.slf4j", "a/b", "2.0.12"},
		{"org.slf4j", "slf4j-api", "1.0/../../etc"},
		{"/etc/passwd", "slf4j-api", "2.0.12"},
		{"org..slf4j", "slf4j-api", "2.0.12"},
		{"org.slf4j\x00", "slf4j-api", "2.0.12"},
		{"org.slf4j", "slf4j\x00api", "2.0.12"},
		{"org.slf4j", "slf4j-api", "2.0.12\x00"},
		{"C:evil", "slf4j-api", "2.0.12"},
	}
	for _, tc := range badCoords {
		lp, sp := gradleFindCachedArtifact(cacheFilesDir, tc[0], tc[1], tc[2])
		if lp != "" || sp != "" {
			t.Errorf("gradleFindCachedArtifact(%q, %q, %q) = (%q, %q), want empty", tc[0], tc[1], tc[2], lp, sp)
		}
	}
}
