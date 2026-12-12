package deps

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPythonPathTraversalProtection(t *testing.T) {
	// 1. pythonParsePEP508 must reject traversal and malformed package names.
	badSpecs := []string{
		"",
		".",
		"..",
		"...",
		"../../etc/passwd",
		"../secret>=1.0",
		"foo/bar>=1.0",
		`foo\bar==1.0`,
		"/etc/passwd",
		".. @ https://example.com/pkg.whl",
		"../../etc/passwd @ file:///tmp/pkg.whl",
		"foo/bar @ https://example.com/pkg.whl",
		"a..b>=1.0",
		"pkg\x00evil==1.0",
	}
	for _, spec := range badSpecs {
		if req, ok := pythonParsePEP508(spec, "direct"); ok {
			t.Errorf("pythonParsePEP508(%q) unexpectedly accepted: %+v", spec, req)
		}
	}

	// Valid PEP 508 specs must still parse cleanly.
	goodSpecs := []struct {
		spec string
		name string
	}{
		{"fastapi>=0.111.0", "fastapi"},
		{"uvicorn[standard]==0.30.1", "uvicorn"},
		{"zope.interface==6.1", "zope.interface"},
		{"my_pkg @ https://example.com/my_pkg-1.0.whl", "my_pkg"},
		{"scikit-learn (~=1.4)", "scikit-learn"},
	}
	for _, tc := range goodSpecs {
		req, ok := pythonParsePEP508(tc.spec, "direct")
		if !ok || req.Name != tc.name {
			t.Errorf("pythonParsePEP508(%q) = (%+v, %v), want Name=%q", tc.spec, req, ok, tc.name)
		}
	}

	// 2. pythonFindPackageInSitePackages must never escape site-packages.
	base := t.TempDir()
	sitePackages := filepath.Join(base, ".venv", "lib", "python3.12", "site-packages")
	if err := os.MkdirAll(filepath.Join(sitePackages, "fastapi"), 0o755); err != nil {
		t.Fatal(err)
	}
	multiWriteFile(t, filepath.Join(sitePackages, "six.py"), "VERSION = '1.16'\n")

	// Create target directories/files outside site-packages to prove traversal does not match them.
	outsideDir := filepath.Join(base, ".venv", "lib", "python3.12", "secret")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	multiWriteFile(t, filepath.Join(base, ".venv", "lib", "python3.12", "leak.py"), "x = 1\n")

	if got := pythonFindPackageInSitePackages(sitePackages, "fastapi"); got != filepath.Join(sitePackages, "fastapi") {
		t.Errorf("pythonFindPackageInSitePackages(fastapi) = %q", got)
	}
	if got := pythonFindPackageInSitePackages(sitePackages, "six"); got != filepath.Join(sitePackages, "six.py") {
		t.Errorf("pythonFindPackageInSitePackages(six) = %q", got)
	}

	traversalNames := []string{
		"",
		".",
		"..",
		"../secret",
		"../leak",
		"../../etc/passwd",
		"/etc/passwd",
		outsideDir,
		`..\secret`,
		"a/b",
		"a..b",
		"fastapi\x00",
	}
	for _, name := range traversalNames {
		if got := pythonFindPackageInSitePackages(sitePackages, name); got != "" {
			t.Errorf("pythonFindPackageInSitePackages(%q) = %q, want empty string", name, got)
		}
	}

	// 3. Poetry dependency keys with traversal must be ignored.
	parsed := pythonParsePyproject(`
[tool.poetry]
name = "demo"
version = "0.1.0"

[tool.poetry.dependencies]
python = "^3.11"
"../../etc/passwd" = "1.0"
".." = "1.0"
requests = "^2.31.0"
`)
	if len(parsed.Dependencies) != 1 || parsed.Dependencies[0].Name != "requests" {
		t.Errorf("unexpected poetry parsed dependencies: %+v", parsed.Dependencies)
	}
}

func TestPythonProviderEnvOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock binary test")
	}

	ws := t.TempDir()
	multiWriteFile(t, filepath.Join(ws, "pyproject.toml"), "[project]\nname = \"env-py\"\nversion = \"0.1.0\"\n")
	multiWriteFile(t, filepath.Join(ws, "uv.lock"), "version = 1\n")
	sp := filepath.Join(ws, ".venv", "lib", "python3.12", "site-packages")
	if err := os.MkdirAll(sp, 0o755); err != nil {
		t.Fatal(err)
	}

	mockPip := filepath.Join(ws, ".venv", "bin", "pip")
	multiWriteExecScript(t, mockPip, `#!/bin/sh
if [ "$PIP_INDEX_URL" = "https://pypi.internal.example/simple" ]; then
  echo '[{"name":"httpx","version":"0.27.2"}]'
  exit 0
fi
exit 1
`)

	mockUV := filepath.Join(t.TempDir(), "mock-uv")
	multiWriteExecScript(t, mockUV, `#!/bin/sh
echo "PIP_INDEX_URL=$PIP_INDEX_URL"
echo "UV_CACHE_DIR=$UV_CACHE_DIR"
`)

	p := NewPythonProvider()
	p.UVBin = mockUV
	p.EnvOverrides = func() map[string]string {
		return map[string]string{
			"PIP_INDEX_URL": "https://pypi.internal.example/simple",
			"UV_CACHE_DIR":  "/tmp/provider-uv-cache",
		}
	}

	mod := ModuleDescriptor{ProviderID: "python", Name: "env-py", RootDir: ws}
	ctx := context.Background()

	// LoadGraph forwards EnvOverrides to venv pip list.
	graph, err := p.LoadGraph(ctx, mod)
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if len(graph.Nodes) != 1 || graph.Nodes[0].ID != "httpx" {
		t.Fatalf("expected pip list enriched httpx node using EnvOverrides, got %+v", graph.Nodes)
	}

	// RunAction merges EnvOverrides and allows opts.Env to override keys.
	var out bytes.Buffer
	if err := p.RunAction(ctx, mod, "sync", ActionOpts{
		Env: map[string]string{"UV_CACHE_DIR": "/tmp/action-uv-cache"},
	}, &out); err != nil {
		t.Fatalf("RunAction(sync): %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "PIP_INDEX_URL=https://pypi.internal.example/simple") {
		t.Errorf("missing PIP_INDEX_URL in RunAction output:\n%s", text)
	}
	if !strings.Contains(text, "UV_CACHE_DIR=/tmp/action-uv-cache") {
		t.Errorf("expected ActionOpts.Env to override EnvOverrides:\n%s", text)
	}
}
