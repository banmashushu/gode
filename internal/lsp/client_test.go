package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEnsureEnvPathDir(t *testing.T) {
	env := []string{"HOME=/Users/dev", "PATH=/usr/bin:/bin"}
	got := ensureEnvPathDir(env, "/Users/dev/.g/go/bin")
	var pathVal string
	for _, kv := range got {
		if strings.HasPrefix(kv, "PATH=") {
			pathVal = kv[len("PATH="):]
		}
	}
	parts := filepath.SplitList(pathVal)
	if len(parts) != 3 || parts[0] != "/Users/dev/.g/go/bin" {
		t.Fatalf("expected prepended dir in PATH, got %q", pathVal)
	}

	// Idempotent when already present.
	got2 := ensureEnvPathDir(got, "/Users/dev/.g/go/bin")
	for _, kv := range got2 {
		if strings.HasPrefix(kv, "PATH=") {
			if kv[len("PATH="):] != pathVal {
				t.Fatalf("expected idempotent PATH, got %q vs %q", kv[len("PATH="):], pathVal)
			}
		}
	}
}

func TestDefaultGoplsSettingsIncludesFiltersAndBuildFlags(t *testing.T) {
	c := &Client{buildFlags: []string{"-mod=readonly"}}
	opts := c.defaultGoplsSettings()
	filters, ok := opts["directoryFilters"].([]string)
	if !ok || !slices.Contains(filters, "-**/node_modules") || !slices.Contains(filters, "-**/vendor") {
		t.Fatalf("unexpected directoryFilters: %#v", opts["directoryFilters"])
	}
	flags, ok := opts["buildFlags"].([]string)
	if !ok || !slices.Equal(flags, []string{"-mod=readonly"}) {
		t.Fatalf("unexpected buildFlags: %#v", opts["buildFlags"])
	}
	if opts["diagnosticsDelay"] != "1s" {
		t.Fatalf("unexpected diagnosticsDelay: %#v", opts["diagnosticsDelay"])
	}
	if opts["symbolScope"] != "workspace" {
		t.Fatalf("unexpected symbolScope: %#v", opts["symbolScope"])
	}
	if !slices.Contains(filters, "-**/docs") || !slices.Contains(filters, "-**/coverage") {
		t.Fatalf("expected expanded directoryFilters to include docs/coverage: %#v", filters)
	}
}

func TestApplyGoplsMemoryEnv(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv("GOGC", "")

	env := applyGoplsMemoryEnv([]string{"PATH=/usr/bin"}, "")
	var gotMemLimit, gotGOGC string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GOMEMLIMIT=") {
			gotMemLimit = kv[len("GOMEMLIMIT="):]
		}
		if strings.HasPrefix(kv, "GOGC=") {
			gotGOGC = kv[len("GOGC="):]
		}
	}
	if gotMemLimit != defaultGoplsMemLimit {
		t.Fatalf("GOMEMLIMIT = %q, want %q", gotMemLimit, defaultGoplsMemLimit)
	}
	if gotGOGC != "" {
		t.Fatalf("expected GOGC to remain unset for gopls, got %q", gotGOGC)
	}

	// Custom profile limit (e.g. "768MiB") and "off" (unlimited) must be honored.
	envLow := applyGoplsMemoryEnv([]string{"PATH=/usr/bin"}, "768MiB")
	foundLow := false
	for _, kv := range envLow {
		if kv == "GOMEMLIMIT=768MiB" {
			foundLow = true
		}
	}
	if !foundLow {
		t.Fatalf("expected GOMEMLIMIT=768MiB, got %v", envLow)
	}
	envOff := applyGoplsMemoryEnv([]string{"PATH=/usr/bin"}, "off")
	for _, kv := range envOff {
		if strings.HasPrefix(kv, "GOMEMLIMIT=") {
			t.Fatalf("expected GOMEMLIMIT omitted when memLimit=off, got %q", kv)
		}
	}

	// User-supplied GOMEMLIMIT must be respected.
	t.Setenv("GOMEMLIMIT", "4GiB")
	env2 := applyGoplsMemoryEnv([]string{"PATH=/usr/bin", "GOMEMLIMIT=4GiB"}, "768MiB")
	for _, kv := range env2 {
		if strings.HasPrefix(kv, "GOMEMLIMIT=") && kv != "GOMEMLIMIT=4GiB" {
			t.Fatalf("expected user GOMEMLIMIT to be preserved, got %q", kv)
		}
	}
}

func TestBuildGoplsSettingsScopedDirsAndLightweightTagView(t *testing.T) {
	cfg := GoplsConfig()
	cfg.ScopedDirs = []string{"app", "cmd/serve"}
	cfg.ExtraExcludeDirs = []string{"**/mocks", "-**/generated"}
	opts := BuildGoplsSettings(cfg, nil)

	if opts["symbolScope"] != "workspace" {
		t.Fatalf("symbolScope = %v, want workspace", opts["symbolScope"])
	}
	if opts["diagnosticsDelay"] != "1s" {
		t.Fatalf("diagnosticsDelay = %v, want 1s", opts["diagnosticsDelay"])
	}
	filters, _ := opts["directoryFilters"].([]string)
	if len(filters) < 5 || filters[0] != "-" || filters[1] != "+app" || filters[2] != "+cmd/serve" {
		t.Fatalf("unexpected scoped directoryFilters prefix: %v", filters)
	}
	hasMocks, hasGen := false, false
	for _, f := range filters {
		if f == "-**/mocks" {
			hasMocks = true
		}
		if f == "-**/generated" {
			hasGen = true
		}
	}
	if !hasMocks || !hasGen {
		t.Fatalf("expected custom exclusions -**/mocks and -**/generated in %v", filters)
	}
	lenses, _ := opts["codelenses"].(map[string]any)
	if lenses["tidy"] != true || lenses["upgrade_dependency"] != true || lenses["run_govulncheck"] != true || lenses["generate"] != true {
		t.Fatalf("expected selective codelenses enabled, got %v", lenses)
	}
	if lenses["regenerate_cgo"] != false || lenses["test"] != false || lenses["vendor"] != false {
		t.Fatalf("expected unused codelenses disabled, got %v", lenses)
	}

	// LightweightTagView uses Save-triggered diagnostics and omits inlay hints.
	tagCfg := GoplsConfig()
	tagCfg.LightweightTagView = true
	tagOpts := BuildGoplsSettings(tagCfg, []string{"-tags=wireinject"})
	if tagOpts["diagnosticsTrigger"] != "Save" {
		t.Fatalf("expected diagnosticsTrigger=Save for LightweightTagView, got %v", tagOpts["diagnosticsTrigger"])
	}
	if _, hasHints := tagOpts["hints"]; hasHints {
		t.Fatalf("expected hints omitted for LightweightTagView")
	}
	if got := FormatBytesShort(512 * 1024 * 1024); got != "512 MB" {
		t.Fatalf("FormatBytesShort(512MiB) = %q, want 512 MB", got)
	}
	if got := FormatBytesShort(1536 * 1024 * 1024); got != "1.5 GB" {
		t.Fatalf("FormatBytesShort(1.5GiB) = %q, want 1.5 GB", got)
	}
}

func TestClientProgressTracking(t *testing.T) {
	c := &Client{progressItems: make(map[string]progressEntry)}
	var events []string
	c.SetProgressHandler(func(summary string) {
		events = append(events, summary)
	})

	c.handleNotification(rpcMessage{
		Method: "$/progress",
		Params: json.RawMessage(`{"token":"ws-1","value":{"kind":"begin","title":"Setting up workspace"}}`),
	})
	if got := c.ProgressStatus(); got != "Setting up workspace" {
		t.Fatalf("ProgressStatus after begin = %q, want %q", got, "Setting up workspace")
	}

	c.handleNotification(rpcMessage{
		Method: "$/progress",
		Params: json.RawMessage(`{"token":"ws-1","value":{"kind":"report","message":"Loading packages..."}}`),
	})
	if got := c.ProgressStatus(); got != "Setting up workspace: Loading packages..." {
		t.Fatalf("ProgressStatus after report = %q, want %q", got, "Setting up workspace: Loading packages...")
	}

	// Overlapping numeric token takes precedence until ended.
	c.handleNotification(rpcMessage{
		Method: "$/progress",
		Params: json.RawMessage(`{"token":42,"value":{"kind":"begin","title":"Indexing"}}`),
	})
	if got := c.ProgressStatus(); got != "Indexing" {
		t.Fatalf("ProgressStatus with nested token = %q, want %q", got, "Indexing")
	}

	c.handleNotification(rpcMessage{
		Method: "$/progress",
		Params: json.RawMessage(`{"token":42,"value":{"kind":"end"}}`),
	})
	if got := c.ProgressStatus(); got != "Setting up workspace: Loading packages..." {
		t.Fatalf("ProgressStatus after nested end = %q, want %q", got, "Setting up workspace: Loading packages...")
	}

	c.handleNotification(rpcMessage{
		Method: "$/progress",
		Params: json.RawMessage(`{"token":"ws-1","value":{"kind":"end"}}`),
	})
	if got := c.ProgressStatus(); got != "" {
		t.Fatalf("ProgressStatus after all ended = %q, want empty", got)
	}

	wantEvents := []string{
		"Setting up workspace",
		"Setting up workspace: Loading packages...",
		"Indexing",
		"Setting up workspace: Loading packages...",
		"",
	}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("progress events = %#v, want %#v", events, wantEvents)
	}
}

func TestClientCallSendsCancelRequestOnTimeout(t *testing.T) {
	srvRead, cliWrite := io.Pipe()
	defer srvRead.Close()
	defer cliWrite.Close()

	c := &Client{
		stdin:         cliWrite,
		pending:       make(map[int64]chan pendingResponse),
		progressItems: make(map[string]progressEntry),
		done:          make(chan struct{}),
	}

	received := make(chan rpcMessage, 4)
	go func() {
		r := bufio.NewReader(srvRead)
		for {
			contentLen := -1
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimRight(line, "\r\n")
				if line == "" {
					break
				}
				if strings.HasPrefix(strings.ToLower(line), "content-length:") {
					n, err := strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
					if err == nil {
						contentLen = n
					}
				}
			}
			if contentLen <= 0 {
				continue
			}
			body := make([]byte, contentLen)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			var msg rpcMessage
			if err := json.Unmarshal(body, &msg); err == nil {
				received <- msg
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := c.Call(ctx, "textDocument/definition", map[string]any{"x": 1}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call err = %v, want context.DeadlineExceeded", err)
	}

	var first, second rpcMessage
	select {
	case first = <-received:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for initial RPC request")
	}
	if first.Method != "textDocument/definition" || first.ID == nil {
		t.Fatalf("unexpected first message: %+v", first)
	}

	select {
	case second = <-received:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for $/cancelRequest notification")
	}
	if second.Method != "$/cancelRequest" {
		t.Fatalf("second message method = %q, want $/cancelRequest", second.Method)
	}
	var cancelParams struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(second.Params, &cancelParams); err != nil {
		t.Fatalf("unmarshal cancel params: %v", err)
	}
	var wantID int64
	if err := json.Unmarshal(*first.ID, &wantID); err != nil {
		t.Fatalf("unmarshal first id: %v", err)
	}
	if cancelParams.ID != wantID {
		t.Fatalf("cancelRequest id = %d, want %d", cancelParams.ID, wantID)
	}
}

func TestClientCloseDoesNotHangWhenGrandchildHoldsStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group grandchild stderr test")
	}

	// Simulate gopls spawning a background helper (e.g. telemetry/go list) that
	// inherits stderr while the parent ignores shutdown and stays blocked reading stdin.
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & cat")
	startInOwnProcessGroup(cmd)
	cmd.WaitDelay = 500 * time.Millisecond

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}

	c := &Client{
		cmd:           cmd,
		stdin:         stdin,
		stdout:        bufio.NewReader(stdout),
		stderr:        boundedBuffer{max: maxStderrBytes},
		pending:       make(map[int64]chan pendingResponse),
		progressItems: make(map[string]progressEntry),
		done:          make(chan struct{}),
	}
	cmd.Stderr = &c.stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	go c.readLoop()

	// Give the shell a moment to fork the background sleep grandchild holding stderr.
	time.Sleep(80 * time.Millisecond)

	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 4*time.Second {
		t.Fatalf("Client.Close() hung waiting for grandchild stderr: took %v", elapsed)
	}
}

func TestApplyServerEnvAppliesToolchainAndPrependsGOROOTBin(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	tmp := t.TempDir()
	customGoroot := filepath.Join(tmp, "go1.24.2")
	customGoBinDir := filepath.Join(customGoroot, "bin")
	if err := os.MkdirAll(customGoBinDir, 0o755); err != nil {
		t.Fatalf("mkdir custom goroot bin: %v", err)
	}
	goName := "go"
	if runtime.GOOS == "windows" {
		goName = "go.exe"
	}
	if err := os.WriteFile(filepath.Join(customGoBinDir, goName), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake go binary: %v", err)
	}

	oldGoDir := filepath.Join(tmp, "old-go", "bin")
	goplsDir := filepath.Join(tmp, "gopls-bin")
	cfg := GoplsConfig()
	cfg.Env = map[string]string{
		"GOROOT":    customGoroot,
		"GOPROXY":   "https://goproxy.cn,direct",
		"GOPRIVATE": "corp.example.com/*",
	}

	baseEnv := []string{
		"HOME=" + tmp,
		"PATH=" + oldGoDir + string(filepath.ListSeparator) + "/usr/bin",
	}
	got := applyServerEnv(baseEnv, cfg, filepath.Join(goplsDir, "gopls"))

	if v := envValue(got, "GOROOT"); v != customGoroot {
		t.Fatalf("GOROOT = %q, want %q", v, customGoroot)
	}
	if v := envValue(got, "GOPROXY"); v != "https://goproxy.cn,direct" {
		t.Fatalf("GOPROXY = %q, want https://goproxy.cn,direct", v)
	}
	if v := envValue(got, "GOPRIVATE"); v != "corp.example.com/*" {
		t.Fatalf("GOPRIVATE = %q, want corp.example.com/*", v)
	}
	pathParts := filepath.SplitList(envValue(got, "PATH"))
	if len(pathParts) == 0 || filepath.Clean(pathParts[0]) != filepath.Clean(customGoBinDir) {
		t.Fatalf("expected custom GOROOT/bin (%q) at front of PATH, got %v", customGoBinDir, pathParts)
	}
	if !slices.Contains(pathParts, goplsDir) {
		t.Fatalf("expected gopls bin dir (%q) in PATH, got %v", goplsDir, pathParts)
	}

	// Verify JAVA_HOME override prepends <JAVA_HOME>/bin for jdtls.
	customJavaHome := filepath.Join(tmp, "jdk21")
	customJavaBin := filepath.Join(customJavaHome, "bin")
	if err := os.MkdirAll(customJavaBin, 0o755); err != nil {
		t.Fatalf("mkdir custom java bin: %v", err)
	}
	javaCfg := ServerConfig{
		Name:       "jdtls",
		Command:    "jdtls",
		LanguageID: "java",
		Env:        map[string]string{"JAVA_HOME": customJavaHome},
	}
	javaGot := applyServerEnv(baseEnv, javaCfg, filepath.Join(tmp, "jdtls-bin", "jdtls"))
	if v := envValue(javaGot, "JAVA_HOME"); v != customJavaHome {
		t.Fatalf("JAVA_HOME = %q, want %q", v, customJavaHome)
	}
	javaPathParts := filepath.SplitList(envValue(javaGot, "PATH"))
	if len(javaPathParts) == 0 || filepath.Clean(javaPathParts[0]) != filepath.Clean(customJavaBin) {
		t.Fatalf("expected custom JAVA_HOME/bin (%q) at front of PATH, got %v", customJavaBin, javaPathParts)
	}
}

func TestFindToolFallbackDiscoversVersionManagedGoSDKs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX HOME-based fallback discovery test")
	}
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("GOROOT", "")
	t.Setenv("GOPATH", "")

	// Use a unique synthetic tool name so host binaries in /opt/homebrew/bin or /usr/local/go/bin cannot interfere.
	const toolName = "gode-synthetic-go-tool"
	mkBin := func(relDir string) string {
		dir := filepath.Join(fakeHome, relDir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		p := filepath.Join(dir, toolName)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		return p
	}

	// 1. GoLand / golang.org/dl ~/sdk/go*/bin should pick newest version naturally (1.24.11 > 1.24.2 > 1.9.7).
	mkBin(filepath.Join("sdk", "go1.9.7", "bin"))
	mkBin(filepath.Join("sdk", "go1.24.2", "bin"))
	newestSDK := mkBin(filepath.Join("sdk", "go1.24.11", "bin"))
	if got := findToolFallback(toolName); got != newestSDK {
		t.Fatalf("findToolFallback(%q) = %q, want newest SDK %q", toolName, got, newestSDK)
	}

	// 2. mise XDG shims directory (~/.local/share/mise/shims) takes precedence over globbed installs.
	miseShim := mkBin(filepath.Join(".local", "share", "mise", "shims"))
	if got := findToolFallback(toolName); got != miseShim {
		t.Fatalf("findToolFallback(%q) with mise shim = %q, want %q", toolName, got, miseShim)
	}

	// 3. goenv shims (~/.goenv/shims) are discovered.
	goenvShim := mkBin(filepath.Join(".goenv", "shims"))
	if got := findToolFallback(toolName); got != goenvShim {
		t.Fatalf("findToolFallback(%q) with goenv shim = %q, want %q", toolName, got, goenvShim)
	}

	// 4. Explicit GOROOT env takes top priority.
	envGoroot := filepath.Join(fakeHome, "custom-goroot")
	gorootBin := mkBin(filepath.Join("custom-goroot", "bin"))
	t.Setenv("GOROOT", envGoroot)
	if got := findToolFallback(toolName); got != gorootBin {
		t.Fatalf("findToolFallback(%q) with GOROOT = %q, want %q", toolName, got, gorootBin)
	}
}
