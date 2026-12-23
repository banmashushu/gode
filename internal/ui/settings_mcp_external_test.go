package ui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/mcpconfig"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func newExternalMCPTestApp(t *testing.T) (*App, string, string, string) {
	t.Helper()
	projRoot := t.TempDir()
	homeDir := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "mcp-backups")
	cfgPath := filepath.Join(t.TempDir(), "settings.json")

	eng, err := engine.New(projRoot, "test")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", cfgPath)
	cleanupTestApp(t, app)
	// Isolate parallel external-MCP tests from GlobalHub() redraw broadcasts
	// triggered by sibling t.Parallel() tests calling switchWorkspace().
	if app.agents.hubUnsub != nil {
		app.agents.hubUnsub()
		app.agents.hubUnsub = nil
	}
	app.ai.delegationHub = ai.NewHub(t.TempDir())
	t.Cleanup(func() {
		app.winClosed.Store(true)
		app.stopAllTimers()
		app.cleanupPerAppCaches()
		app.closePlugins()
		if app.ai.mgr != nil {
			app.ai.mgr.Close()
		}
		if app.eng != nil && app.eng != eng {
			_ = app.eng.Close()
		}
	})
	app.mcpHomeDirOverride = homeDir
	app.extMCP.backupDirOverride = backupDir
	return app, homeDir, projRoot, cfgPath
}

// externalMCPCallbackQueue returns a testPostUIHook that queues only callbacks
// posted by the external MCP settings page. Tests that hold back one particular
// callback need it: writing a config file also wakes the workspace file watcher,
// whose refresh can arrive first and be mistaken for the awaited callback.
func externalMCPCallbackQueue(ch chan<- func()) func(func()) {
	return func(fn func()) {
		pcs := make([]uintptr, 8)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".(*App).postUI") {
				if poster, _ := frames.Next(); filepath.Base(poster.File) == "settings_mcp_external.go" {
					ch <- fn
				}
				return
			}
			if !more {
				return
			}
		}
	}
}

func drainPostUICallbacks(t *testing.T, ch <-chan func(), cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case fn := <-ch:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for postUI condition")
		}
	}
}

// TestSettingsExternalMCPDefaultProductionPathZeroProbesAndZeroSubprocesses verifies P1-6 & P1-3
// on the ACTUAL default production path (with hasLiveWindow=true so probeLocalCLIsAsync would run
// if still called, NO skipCLIProbe bypass, async postUI dispatcher, and canary executables in PATH).
func TestSettingsExternalMCPDefaultProductionPathZeroProbesAndZeroSubprocesses(t *testing.T) {
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	// Simulate a real live window (isHeadless() == false) + async postUI dispatcher!
	uiCallbacks := make(chan func(), 64)
	app.hasLiveWindow.Store(true)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	// Install canary executables in PATH to prove ZERO subprocesses are spawned
	// on the default Settings -> AI & MCP path (opening page, tab switches, filters,
	// refresh, copy confirmation, and frozen preview).
	spawnLog := filepath.Join(t.TempDir(), "spawned.log")
	if runtime.GOOS != "windows" {
		binDir := t.TempDir()
		script := "#!/bin/sh\necho \"$0 $*\" >> \"" + spawnLog + "\"\nexit 0\n"
		for _, name := range []string{"claude", "codex", "codex-acp", "cursor-agent", "agy", "npx", "node", "uvx"} {
			p := filepath.Join(binDir, name)
			if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
				t.Fatalf("write canary %s: %v", name, err)
			}
		}
		t.Setenv("PATH", binDir)
	}

	// 1. Claude user (~/.claude.json): user-level devops (shadowed by project) + reserved "gode".
	writeTestFile(t, filepath.Join(homeDir, ".claude.json"), `{
  "mcpServers": {
    "devops": {
      "type": "http",
      "url": "https://user-devops.example.com/mcp",
      "headers": {
        "Authorization": "Bearer SECRET_CLAUDE_USER_TOKEN_999"
      }
    },
    "gode": {
      "type": "http",
      "url": "http://127.0.0.1:64345/mcp"
    }
  }
}`)

	// 2. Project .mcp.json: overrides devops (Effective) + project STDIO local-tool with raw secrets.
	writeTestFile(t, filepath.Join(projRoot, ".mcp.json"), `{
  "mcpServers": {
    "devops": {
      "type": "http",
      "url": "https://proj-devops.example.com/mcp",
      "headers": {
        "Authorization": "Bearer ${DEVOPS_TOKEN}"
      }
    },
    "local-tool": {
      "command": "node",
      "args": ["tools/mcp.js", "--dsn", "postgres://admin:SECRET_DB_PASS_777@db.local:5432/app"],
      "env": {
        "API_SECRET": "SECRET_STDIO_ENV_888",
        "LOG_LEVEL": "info"
      }
    }
  }
}`)

	// 3. Codex ~/.codex/config.toml (includes a third-party "Gode" reserved-name conflict).
	writeTestFile(t, filepath.Join(homeDir, ".codex", "config.toml"), `[mcp_servers.codex-api]
url = "https://codex.example.com/mcp"
http_headers = { Authorization = "Bearer SECRET_CODEX_666" }

[mcp_servers.Gode]
url = "https://thirdparty-gode.example.com/mcp"
`)

	// 4. Cursor ~/.cursor/mcp.json.
	writeTestFile(t, filepath.Join(homeDir, ".cursor", "mcp.json"), `{
  "mcpServers": {
    "cursor-docs": {
      "url": "https://user:SECRET_CURSOR_555@docs.example.com/mcp?api_key=SECRET_Q_444"
    }
  }
}`)

	// 5. Antigravity ~/.gemini/config/mcp_config.json.
	writeTestFile(t, filepath.Join(homeDir, ".gemini", "config", "mcp_config.json"), `{
  "mcpServers": {
    "agy-srv": {
      "url": "https://agy.example.com/mcp"
    }
  }
}`)

	tt := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(12).Gap(12).Children(func() {
				app.settingsMCPPage(c, p)
			})
		})
	}, 900, 1800)

	// P1-3: Rendering settingsMCPPage directly BEFORE navigation does NOT run synchronous DiscoverLocalConfigs!
	tt.Frame()
	if app.extMCP.discoveryLoaded {
		t.Fatalf("settingsExternalMCPSection must never run DiscoverLocalConfigs synchronously inside view build")
	}

	// Open Settings -> AI & MCP via production entry point -> triggers async static discovery ONLY.
	app.openSettings("mcp")
	if !app.extMCP.discovering {
		t.Fatalf("expected openSettings(mcp) to start async static discovery off the UI thread")
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return app.extMCP.discoveryLoaded })
	tt.Frame()

	// Verify helpful manual CLI scan prompt & clean outbound/inbound card separation.
	if !tt.HasText("点击「扫描本机 CLI」检测已安装的 Claude / Codex / ACP 适配器") {
		t.Fatalf("expected explicit manual CLI scan prompt; texts=%v", tt.Texts())
	}
	if !tt.HasText("外部 MCP 服务器管理与分发（供 AI 调用）") {
		t.Fatalf("expected External MCP section heading; texts=%v", tt.Texts())
	}
	if !tt.HasText("外部 Passenger MCP 网关（独立于内置 AI 侧栏）") {
		t.Fatalf("expected Passenger MCP Gateway card heading; texts=%v", tt.Texts())
	}

	// Switch to Read-Only Local Discovery tab.
	app.extMCP.activeTab = "local"
	tt.Frame()

	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"devops",
		"local-tool",
		"codex-api",
		"cursor-docs",
		"agy-srv",
		"gode",
		"实际生效",
		"被覆盖",
		"Gode 网关(下方管理)",
		"保留名冲突(已隔离)",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in local discovery view; got:\n%s", want, joined)
		}
	}

	// Verify ZERO raw plaintext secrets appear anywhere in rendered UI text!
	rawSecrets := []string{
		"SECRET_CLAUDE_USER_TOKEN_999",
		"SECRET_DB_PASS_777",
		"SECRET_STDIO_ENV_888",
		"SECRET_CODEX_666",
		"SECRET_CURSOR_555",
		"SECRET_Q_444",
	}
	for _, sec := range rawSecrets {
		if strings.Contains(joined, sec) {
			t.Fatalf("raw secret %q leaked into local discovery UI text!", sec)
		}
	}

	// Trigger manual Refresh (async) & client filters.
	prevSeq := app.extMCP.discoverSeq
	if err := tt.Click("刷新本地扫描"); err != nil {
		t.Fatalf("click 刷新本地扫描: %v", err)
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering && app.extMCP.discoverSeq > prevSeq })

	app.extMCP.localFilter = string(mcpconfig.TargetCodexUser)
	tt.Frame()
	if !tt.HasText("codex-api") || tt.HasText("cursor-docs") {
		t.Fatalf("expected codex filter to show codex-api and hide cursor-docs; texts=%v", tt.Texts())
	}

	app.extMCP.localFilter = string(mcpconfig.TargetClaudeProject)
	tt.Frame()
	if !tt.HasText("local-tool") || tt.HasText("codex-api") {
		t.Fatalf("expected project .mcp.json filter to show local-tool and hide codex-api")
	}

	// Open the project STDIO copy confirmation drawer & confirm copy -> must NOT save plaintext to settings.json,
	// instead opens masked Add form with banner!
	var localToolNode *mcpconfig.DiscoveredNode
	for i := range app.extMCP.discoveredNodes {
		if app.extMCP.discoveredNodes[i].RawName == "local-tool" {
			cp := app.extMCP.discoveredNodes[i]
			localToolNode = &cp
			break
		}
	}
	if localToolNode == nil {
		t.Fatalf("expected local-tool in discoveredNodes")
	}
	app.extMCP.pendingCopyNode = localToolNode
	tt.Frame()

	confirmJoined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"确认静态复制项目/本地 STDIO 服务器到托管库",
		"sourceFile:",
		"projectRoot:",
		"execCwd:",
		"command: node",
		"API_SECRET=***",
	} {
		if !strings.Contains(confirmJoined, want) {
			t.Fatalf("expected %q in project STDIO copy confirmation; got:\n%s", want, confirmJoined)
		}
	}
	for _, sec := range rawSecrets {
		if strings.Contains(confirmJoined, sec) {
			t.Fatalf("raw secret %q leaked into copy confirmation drawer!", sec)
		}
	}

	// Build a preview on hub tab as well (async).
	app.extMCP.activeTab = "hub"
	app.triggerBuildExternalMCPPreview()
	tt.Frame()

	// P1-6 ASSERTION: ZERO CLI probes and ZERO subprocesses on the entire default production path!
	if app.extMCP.cliProbeCount != 0 || app.ai.claudeChecking || app.ai.claudeChecked || app.ai.acpChecking || app.ai.acpChecked {
		t.Fatalf("default Settings -> AI & MCP path must NOT probe CLIs: count=%d claude=(%v,%v) acp=(%v,%v)",
			app.extMCP.cliProbeCount, app.ai.claudeChecking, app.ai.claudeChecked, app.ai.acpChecking, app.ai.acpChecked)
	}
	if data, err := os.ReadFile(spawnLog); err == nil && len(data) > 0 {
		t.Fatalf("default Settings -> AI & MCP path spawned subprocess(es): %s", string(data))
	}

	// Explicitly clicking "扫描本机 CLI" (ai-set-scan-cli) MUST trigger CLI probing!
	probeTriggered := false
	app.extMCP.testCLIProbeHook = func(force bool) {
		if force {
			probeTriggered = true
		}
	}
	if err := tt.Click("扫描本机 CLI"); err != nil {
		t.Fatalf("click 扫描本机 CLI: %v (texts=%v)", err, tt.Texts())
	}
	if !probeTriggered || app.extMCP.cliProbeCount != 1 {
		t.Fatalf("clicking ai-set-scan-cli must explicitly trigger CLI probe: triggered=%v count=%d", probeTriggered, app.extMCP.cliProbeCount)
	}
}

// TestSettingsExternalMCPFormSecretRejectionPersistenceAndMultiWindowSync verifies:
// - P0-1: saveExternalMCPForm rejects plaintext headers/env/URL & internal gateway leaks with zero memory/disk mutation
// - P0-1: copyDiscoveredNodeToManaged rejects gateway leaks & redirects plaintext nodes to masked Add form with banner
// - P1-8: disk write failure keeps draft open without mutating memory; multi-window save preserves sibling prefs & broadcasts hub
// - P1-11: switching to STDIO resets draftAuthMode = AuthNone and clears headers
// - P2-3: parseExternalMCPArgsLines strips a single trailing newline without appending a spurious "" arg
func TestSettingsExternalMCPFormSecretRejectionPersistenceAndMultiWindowSync(t *testing.T) {
	app, _, _, cfgPath := newExternalMCPTestApp(t)

	// 1. P2-3: parseExternalMCPArgsLines strips trailing newline without spurious "" arg,
	// while preserving spaces and intentional interior blank lines.
	if got := parseExternalMCPArgsLines(""); got != nil {
		t.Fatalf("empty args must be nil, got %#v", got)
	}
	if got := parseExternalMCPArgsLines("\n"); got != nil {
		t.Fatalf("single newline args must be nil, got %#v", got)
	}
	gotTrailing := parseExternalMCPArgsLines("-y\n@modelcontextprotocol/server-filesystem\n/Users/dev/My Workspace\n")
	wantTrailing := []string{"-y", "@modelcontextprotocol/server-filesystem", "/Users/dev/My Workspace"}
	if len(gotTrailing) != len(wantTrailing) {
		t.Fatalf("trailing newline produced wrong arg count: got %#v want %#v", gotTrailing, wantTrailing)
	}
	for i := range wantTrailing {
		if gotTrailing[i] != wantTrailing[i] {
			t.Fatalf("arg[%d]=%q want %q", i, gotTrailing[i], wantTrailing[i])
		}
	}

	// 2. P1-11: switching to STDIO resets draftAuthMode to AuthNone and clears headers!
	app.openNewExternalMCPForm()
	app.setExternalMCPDraftAuthMode(mcpconfig.AuthHeader)
	app.extMCP.draftHeadersText = "Authorization: Bearer ${API_TOKEN}"
	app.setExternalMCPDraftTransport(mcpconfig.TransportStdio)
	if app.extMCP.draftAuthMode != mcpconfig.AuthNone || app.extMCP.draftHeadersText != "" {
		t.Fatalf("switching to STDIO must reset AuthMode to none and clear headers, got auth=%q headers=%q",
			app.extMCP.draftAuthMode, app.extMCP.draftHeadersText)
	}

	// Even if draftAuthMode is forced to AuthOAuth before saving STDIO, saveExternalMCPForm resets it to AuthNone.
	app.extMCP.draftName = "stdio-clean"
	app.extMCP.draftTransport = mcpconfig.TransportStdio
	app.extMCP.draftAuthMode = mcpconfig.AuthOAuth
	app.extMCP.draftCommand = "npx"
	app.extMCP.draftArgsText = "-y\n@scope/mcp\n/Users/dev/My Workspace/dir with spaces\n"
	app.extMCP.draftEnvText = "WORKSPACE_DIR=/Users/dev/My Workspace\nAPI_KEY=${FS_API_KEY}"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save clean stdio server failed: %v", err)
	}
	if len(app.cfg.AI.ManagedMCPServers) != 1 || app.cfg.AI.ManagedMCPServers[0].AuthMode != mcpconfig.AuthNone {
		t.Fatalf("expected STDIO server saved with AuthMode=none, got %+v", app.cfg.AI.ManagedMCPServers)
	}
	if got := app.cfg.AI.ManagedMCPServers[0].Args; len(got) != 3 || got[2] != "/Users/dev/My Workspace/dir with spaces" {
		t.Fatalf("STDIO args trailing newline or spaces broken: %#v", got)
	}

	// 3. P0-1: Rejects plaintext secrets (header, env, URL userinfo/query) & internal gateway leak
	// WITHOUT mutating memory, closing form, or modifying settings.json!
	beforeDisk, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read settings.json before rejection tests: %v", err)
	}
	secretCases := []struct {
		name      string
		setup     func()
		rawSecret string
	}{
		{
			name: "plaintext header",
			setup: func() {
				app.openNewExternalMCPForm()
				app.extMCP.draftName = "bad-hdr"
				app.extMCP.draftTransport = mcpconfig.TransportHTTP
				app.extMCP.draftURL = "https://api.example.com/mcp"
				app.setExternalMCPDraftAuthMode(mcpconfig.AuthHeader)
				app.extMCP.draftHeadersText = "Authorization: Bearer RAW_HDR_SECRET_999"
			},
			rawSecret: "RAW_HDR_SECRET_999",
		},
		{
			name: "plaintext env",
			setup: func() {
				app.openNewExternalMCPForm()
				app.extMCP.draftName = "bad-env"
				app.extMCP.draftTransport = mcpconfig.TransportStdio
				app.extMCP.draftCommand = "node"
				app.extMCP.draftEnvText = "API_SECRET=RAW_ENV_SECRET_888"
			},
			rawSecret: "RAW_ENV_SECRET_888",
		},
		{
			name: "URL userinfo and query secret",
			setup: func() {
				app.openNewExternalMCPForm()
				app.extMCP.draftName = "bad-url"
				app.extMCP.draftTransport = mcpconfig.TransportHTTP
				app.extMCP.draftURL = "https://admin:RAW_URL_PASS_777@api.example.com/mcp?api_key=RAW_QUERY_666"
			},
			rawSecret: "RAW_URL_PASS_777",
		},
		{
			name: "internal Gode gateway leak",
			setup: func() {
				app.openNewExternalMCPForm()
				app.extMCP.draftName = "bad-gw"
				app.extMCP.draftTransport = mcpconfig.TransportHTTP
				app.extMCP.draftURL = "http://127.0.0.1:64345/mcp"
			},
			rawSecret: "127.0.0.1:64345",
		},
	}
	for _, tc := range secretCases {
		tc.setup()
		err := app.saveExternalMCPForm()
		if err == nil {
			t.Fatalf("case %s: expected saveExternalMCPForm to reject", tc.name)
		}
		if !app.extMCP.formOpen || app.extMCP.formError == "" {
			t.Fatalf("case %s: form must remain open with formError set, got open=%v err=%q", tc.name, app.extMCP.formOpen, app.extMCP.formError)
		}
		if tc.name != "internal Gode gateway leak" && strings.Contains(app.extMCP.formError, tc.rawSecret) {
			t.Fatalf("case %s: raw secret leaked into formError: %q", tc.name, app.extMCP.formError)
		}
		if len(app.cfg.AI.ManagedMCPServers) != 1 {
			t.Fatalf("case %s: rejected save mutated in-memory ManagedMCPServers: %+v", tc.name, app.cfg.AI.ManagedMCPServers)
		}
		afterDisk, _ := os.ReadFile(cfgPath)
		if string(afterDisk) != string(beforeDisk) {
			t.Fatalf("case %s: rejected save modified settings.json on disk", tc.name)
		}
	}

	// 4. Rejects reserved name "gode", duplicate names, duplicate env keys, and deleted record edits.
	for _, reserved := range []string{"gode", "GODE", "  GoDe  "} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = reserved
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = "https://example.com/mcp"
		if err := app.saveExternalMCPForm(); err == nil {
			t.Fatalf("expected reserved name %q to be rejected", reserved)
		}
	}
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "dup-env"
	app.extMCP.draftTransport = mcpconfig.TransportStdio
	app.extMCP.draftCommand = "node"
	app.extMCP.draftEnvText = "FOO=one\nFOO=two"
	if err := app.saveExternalMCPForm(); err == nil || !strings.Contains(err.Error(), "duplicate env key") {
		t.Fatalf("expected duplicate env key error, got: %v", err)
	}

	// 5. P0-1 copyDiscoveredNodeToManaged: rejects gateway leak immediately; redirects plaintext
	// node to masked Add form with guidance banner & preserved project provenance!
	_, gwErr := app.copyDiscoveredNodeToManaged(mcpconfig.DiscoveredNode{
		ClientID: "claude",
		Scope:    mcpconfig.ScopeUser,
		RawName:  "sneaky-gode",
		ServerSpec: mcpconfig.ServerSpec{
			Name:      "sneaky-gode",
			Transport: mcpconfig.TransportHTTP,
			URL:       "http://127.0.0.1:64345/mcp",
		},
	})
	if gwErr == nil || len(app.cfg.AI.ManagedMCPServers) != 1 {
		t.Fatalf("expected internal gateway leak rejected by copyDiscoveredNodeToManaged, err=%v count=%d", gwErr, len(app.cfg.AI.ManagedMCPServers))
	}

	_, secretCopyErr := app.copyDiscoveredNodeToManaged(mcpconfig.DiscoveredNode{
		ClientID:    "claude",
		Scope:       mcpconfig.ScopeProject,
		ConfigPath:  "/tmp/proj/.mcp.json",
		ProjectRoot: "/tmp/proj",
		ExecCwd:     "/tmp/proj",
		RawName:     "proj-secret-tool",
		ServerSpec: mcpconfig.ServerSpec{
			Name:      "proj-secret-tool",
			Transport: mcpconfig.TransportStdio,
			Command:   "node",
			Args:      []string{"tool.js"},
			Env:       map[string]string{"API_TOKEN": "RAW_COPY_SECRET_555", "MODE": "dev"},
		},
	})
	if secretCopyErr == nil {
		t.Fatalf("expected copyDiscoveredNodeToManaged with raw secret to refuse silent save")
	}
	if len(app.cfg.AI.ManagedMCPServers) != 1 {
		t.Fatalf("plaintext copy must NOT persist to ManagedMCPServers; got %d", len(app.cfg.AI.ManagedMCPServers))
	}
	if !app.extMCP.formOpen || app.extMCP.activeTab != "hub" {
		t.Fatalf("expected Add form opened on hub tab, open=%v tab=%q", app.extMCP.formOpen, app.extMCP.activeTab)
	}
	if !strings.Contains(app.extMCP.formBanner, "源配置含明文凭据，无法明文写入 settings.json，请先改为 ${ENV_VAR} 引用后保存") {
		t.Fatalf("expected clear secret guidance banner, got %q", app.extMCP.formBanner)
	}
	if strings.Contains(app.extMCP.draftEnvText, "RAW_COPY_SECRET_555") || !strings.Contains(app.extMCP.draftEnvText, "API_TOKEN=***") {
		t.Fatalf("draft env must be masked without raw secret, got %q", app.extMCP.draftEnvText)
	}
	// Replace masked secret with ${ENV_VAR} and save -> preserves ScopeProject provenance!
	app.extMCP.draftEnvText = "API_TOKEN=${PROJ_API_TOKEN}\nMODE=dev"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("saving after replacing secret with ${ENV_VAR} failed: %v", err)
	}
	if len(app.cfg.AI.ManagedMCPServers) != 2 {
		t.Fatalf("expected 2 managed servers, got %d", len(app.cfg.AI.ManagedMCPServers))
	}
	if prov := app.cfg.AI.ManagedMCPServers[1].Provenance; prov == nil || prov.FromScope != mcpconfig.ScopeProject {
		t.Fatalf("expected ScopeProject provenance preserved through masked copy form, got %+v", prov)
	}

	// 6. P1-8: Disk write failure MUST NOT mutate in-memory ManagedMCPServers and MUST keep form open!
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	writeTestFile(t, blockerFile, "blocker")
	origCfgPath := app.cfgPath
	app.cfgPath = filepath.Join(blockerFile, "settings.json")
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "fail-disk-srv"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://diskfail.example.com/mcp"
	app.extMCP.statusMsg = ""
	if err := app.saveExternalMCPForm(); err == nil {
		t.Fatalf("expected disk write failure error")
	}
	if !app.extMCP.formOpen || app.extMCP.formError == "" || app.extMCP.statusMsg != "" {
		t.Fatalf("disk write failure must keep form open with error and never report success: open=%v formErr=%q statusMsg=%q",
			app.extMCP.formOpen, app.extMCP.formError, app.extMCP.statusMsg)
	}
	if len(app.cfg.AI.ManagedMCPServers) != 2 {
		t.Fatalf("disk write failure must NOT mutate in-memory ManagedMCPServers, got %d", len(app.cfg.AI.ManagedMCPServers))
	}
	app.cfgPath = origCfgPath

	// 7. P1-8: Multi-window save preserves sibling window preferences AND propagates managed hub!
	engB, err := engine.New(t.TempDir(), "winB")
	if err != nil {
		t.Fatalf("engine.New winB: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })
	winB := NewApp(engB, "WinB", cfgPath)
	cleanupTestApp(t, winB)
	winB.cfg = config.Load(cfgPath)
	winBCallbacks := make(chan func(), 8)
	winB.testPostUIHook = func(fn func()) { winBCallbacks <- fn }

	// Register app & winB in windowApps temporarily so snapshotWindowApps() broadcasts across windows!
	keyA := new(mygo.Window)
	keyB := new(mygo.Window)
	winRegMu.Lock()
	if windowApps == nil {
		windowApps = map[*mygo.Window]*App{}
	}
	windowApps[keyA] = app
	windowApps[keyB] = winB
	winRegMu.Unlock()
	t.Cleanup(func() {
		winRegMu.Lock()
		delete(windowApps, keyA)
		delete(windowApps, keyB)
		winRegMu.Unlock()
	})

	// Window B saves an unrelated preference (Theme="light").
	winB.cfg.Theme = "light"
	winB.persistSettings()

	// Window A adds a new managed server -> must preserve winB's Theme="light" on disk AND broadcast to winB!
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "win-a-srv"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://wina.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("winA saveExternalMCPForm failed: %v", err)
	}
	reloaded := config.Load(cfgPath)
	if reloaded.Theme != "light" {
		t.Fatalf("Window A managed hub save overwrote Window B's Theme preference: got %q want light", reloaded.Theme)
	}
	if len(reloaded.AI.ManagedMCPServers) != 3 {
		t.Fatalf("expected 3 managed servers on disk, got %d", len(reloaded.AI.ManagedMCPServers))
	}

	// Drain broadcast to Window B and verify Window B now has all 3 managed servers!
	drainPostUICallbacks(t, winBCallbacks, func() bool { return len(winB.cfg.AI.ManagedMCPServers) == 3 })

	// Even an un-notified sibling window C with stale empty ManagedMCPServers calling persistSettings()
	// must NOT overwrite Window A's managed catalog on disk!
	engC, err := engine.New(t.TempDir(), "winC")
	if err != nil {
		t.Fatalf("engine.New winC: %v", err)
	}
	t.Cleanup(func() { _ = engC.Close() })
	winC := NewApp(engC, "WinC", cfgPath)
	cleanupTestApp(t, winC)
	winC.cfg.AI.ManagedMCPServers = nil
	winC.cfg.MCPMode = "Auto"
	winC.persistSettings()

	reloadedAfterC := config.Load(cfgPath)
	if reloadedAfterC.MCPMode != "Auto" || len(reloadedAfterC.AI.ManagedMCPServers) != 3 {
		t.Fatalf("Window C unrelated persistSettings clobbered managed hub: mode=%q count=%d",
			reloadedAfterC.MCPMode, len(reloadedAfterC.AI.ManagedMCPServers))
	}

	// 8. P1-6: Editing increments ManagedRev, invalidates staged ops, and aborts if deleted!
	srv := app.cfg.AI.ManagedMCPServers[2]
	app.extMCP.stagedOps = []mcpconfig.StagedOp{{
		ID:         "op-stale",
		Action:     mcpconfig.ActionUpsert,
		ManagedID:  srv.ID,
		ManagedRev: srv.ManagedRev,
		TargetID:   mcpconfig.TargetClaudeUser,
		RawName:    srv.Name,
	}}
	app.openEditExternalMCPForm(srv)
	app.extMCP.draftURL = "https://wina-v2.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("edit save failed: %v", err)
	}
	if app.cfg.AI.ManagedMCPServers[2].ManagedRev != 2 || len(app.extMCP.stagedOps) != 0 {
		t.Fatalf("edit did not bump rev or clear staged ops: rev=%d staged=%d",
			app.cfg.AI.ManagedMCPServers[2].ManagedRev, len(app.extMCP.stagedOps))
	}
	app.openEditExternalMCPForm(app.cfg.AI.ManagedMCPServers[2])
	if err := app.deleteManagedMCPServer(srv.ID); err != nil {
		t.Fatalf("deleteManagedMCPServer: %v", err)
	}
	if err := app.saveExternalMCPForm(); err == nil {
		t.Fatalf("expected save to abort when edited managed server was deleted")
	}
}

// TestSettingsExternalMCPConflictDefaultSkipExplicitOverwriteAndOAuthRoundTrip verifies P0-3 & P1-11:
// - Conflicts default to SKIP (AllowOverwrite: false) and cannot be blindly overwritten on apply.
// - Explicit overwrite shows the merged preview and preserves unmodeled client JSON keys (timeout, disabled).
// - OAuth HTTP server without headers reports Synced (NOT permanent conflict) after sync + rediscovery.
func TestSettingsExternalMCPConflictDefaultSkipExplicitOverwriteAndOAuthRoundTrip(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	claudeUserPath := filepath.Join(homeDir, ".claude.json")
	writeTestFile(t, claudeUserPath, `{
  "mcpServers": {
    "shared-cfg": {
      "type": "http",
      "url": "https://old-disk.example.com/mcp",
      "timeout": 45000,
      "disabled": true,
      "customFlag": "keep-me"
    }
  }
}`)
	app.refreshExternalMCPDiscovery()

	// Create managed "shared-cfg" with a new URL.
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "shared-cfg"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://new-managed.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save shared-cfg: %v", err)
	}
	srv := app.cfg.AI.ManagedMCPServers[0]
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)

	// Matrix cell must report Conflict; toggling it MUST stage AllowOverwrite: false (default SKIP!).
	st, _ := app.externalMCPTargetCellState(srv, claudeMeta)
	if st != extCellConflict {
		t.Fatalf("expected extCellConflict, got %v", st)
	}
	app.toggleExternalMCPMatrixCell(srv, claudeMeta)
	if len(app.extMCP.stagedOps) != 1 || app.extMCP.stagedOps[0].AllowOverwrite {
		t.Fatalf("conflict toggle must stage AllowOverwrite=false by default, got %+v", app.extMCP.stagedOps)
	}

	// Build preview -> Conflict row MUST be DefaultSkipped & Blocked!
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("buildExternalMCPPreview: %v", err)
	}
	plan := app.extMCP.frozenPlan
	if plan == nil || !plan.Blocked || len(plan.Rows) != 1 {
		t.Fatalf("expected blocked conflict preview plan, got %+v", plan)
	}
	row := plan.Rows[0]
	if !row.Conflict || !row.DefaultSkipped || row.AllowOverwrite || row.Status != mcpconfig.RowBlocked {
		t.Fatalf("expected conflict row defaulted to SKIP/Blocked, got %+v", row)
	}

	// Attempting apply before explicit overwrite MUST fail and leave ~/.claude.json untouched!
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected apply to fail while conflict is default-skipped")
	}
	diskUnchanged, _ := os.ReadFile(claudeUserPath)
	if !strings.Contains(string(diskUnchanged), "https://old-disk.example.com/mcp") {
		t.Fatalf("default-skipped conflict modified disk file unexpectedly:\n%s", string(diskUnchanged))
	}

	// Render preview drawer and verify distinct Skip (Default) / Explicit Overwrite / Pull buttons!
	tt := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(10).Children(func() {
				app.settingsExternalMCPSection(c, p)
			})
		})
	}, 960, 1400)
	tt.Frame()
	for _, wantBtn := range []string{
		"跳过（默认）",
		"显式覆盖（保留客户端专有字段）",
		"反向拉回 Gode",
	} {
		if !tt.HasText(wantBtn) {
			t.Fatalf("expected conflict button %q in preview drawer; texts=%v", wantBtn, tt.Texts())
		}
	}

	// Click "显式覆盖（保留客户端专有字段）" -> rebuilds frozen preview with AllowOverwrite=true & merged diff!
	if err := tt.Click("显式覆盖（保留客户端专有字段）"); err != nil {
		t.Fatalf("click explicit overwrite button: %v", err)
	}
	plan = app.extMCP.frozenPlan
	if plan == nil || plan.Blocked || len(plan.Rows) != 1 || !plan.Rows[0].AllowOverwrite || plan.Rows[0].Status != mcpconfig.RowReady {
		t.Fatalf("expected unblocked RowReady plan after explicit overwrite, got %+v", plan)
	}
	if !strings.Contains(plan.Rows[0].AfterSnippet, `"timeout": 45000`) || !strings.Contains(plan.Rows[0].AfterSnippet, `"disabled": true`) {
		t.Fatalf("explicit overwrite preview AfterSnippet must show preserved client fields, got:\n%s", plan.Rows[0].AfterSnippet)
	}

	// Apply -> URL updated AND unmodeled client keys (timeout, disabled, customFlag) preserved on disk!
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply explicit overwrite failed: %v", err)
	}
	raw, _ := os.ReadFile(claudeUserPath)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal updated claude.json: %v", err)
	}
	entry := doc["mcpServers"].(map[string]any)["shared-cfg"].(map[string]any)
	if entry["url"] != "https://new-managed.example.com/mcp" {
		t.Fatalf("expected updated URL, got %+v", entry)
	}
	if entry["timeout"] != float64(45000) || entry["disabled"] != true || entry["customFlag"] != "keep-me" {
		t.Fatalf("explicit overwrite lost unmodeled JSON client keys: %+v", entry)
	}

	// P1-11: OAuth HTTP server (no headers) round-trip -> matrix reports Synced (NOT permanent conflict!)
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "oauth-linear"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.setExternalMCPDraftAuthMode(mcpconfig.AuthOAuth)
	app.extMCP.draftURL = "https://mcp.linear.app/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save oauth-linear: %v", err)
	}
	oauthSrv := app.cfg.AI.ManagedMCPServers[1]
	app.toggleExternalMCPMatrixCell(oauthSrv, claudeMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview oauth-linear: %v", err)
	}
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply oauth-linear: %v", err)
	}
	oauthSt, _ := app.externalMCPTargetCellState(oauthSrv, claudeMeta)
	if oauthSt != extCellSynced {
		t.Fatalf("P1-11 violation: OAuth HTTP server reported %v instead of extCellSynced after sync", oauthSt)
	}
}

// TestSettingsExternalMCPReversePullScopeIsolationAndAtomicMultiRow verifies P0-5 & P2-5:
//   - ~/.claude.json with BOTH user and local "shared" entries -> pulling from TargetClaudeUser
//     pulls ONLY the top-level user URL (NEVER the projects[root].mcpServers local URL!).
//   - Multi-row pull failure (external edit on row 2) leaves ZERO partial memory or disk mutation.
//   - When pull + forward (different ManagedIDs) runs and forward fails, committed pull ops are
//     immediately removed from stagedOps!
func TestSettingsExternalMCPReversePullScopeIsolationAndAtomicMultiRow(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, cfgPath := newExternalMCPTestApp(t)

	claudeUserPath := filepath.Join(homeDir, ".claude.json")
	cursorPath := filepath.Join(homeDir, ".cursor", "mcp.json")
	codexPath := filepath.Join(homeDir, ".codex", "config.toml")

	// Same ~/.claude.json contains BOTH user-level and project-local "shared" with DIFFERENT URLs!
	writeTestFile(t, claudeUserPath, `{
  "mcpServers": {
    "shared": {
      "type": "http",
      "url": "https://user-scope-only.example.com/mcp"
    },
    "pull-a": {
      "type": "http",
      "url": "https://pull-a-disk.example.com/mcp"
    }
  },
  "projects": {
    `+jsonQuote(projRoot)+`: {
      "mcpServers": {
        "shared": {
          "type": "http",
          "url": "https://local-scope-wrong.example.com/mcp"
        }
      }
    }
  }
}`)
	writeTestFile(t, cursorPath, `{
  "mcpServers": {
    "pull-b": {
      "url": "https://pull-b-disk.example.com/mcp"
    }
  }
}`)
	writeTestFile(t, codexPath, `[mcp_servers.other]
url = "https://other.example.com/mcp"
`)
	app.refreshExternalMCPDiscovery()

	// Create managed "shared" with a third URL.
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "shared"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://managed-initial.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save shared: %v", err)
	}
	sharedSrv := app.cfg.AI.ManagedMCPServers[0]
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)

	// Stage TargetClaudeUser -> Preview -> choose Pull!
	app.toggleExternalMCPMatrixCell(sharedSrv, claudeMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview shared: %v", err)
	}
	app.setPreviewRowConflictDecision(app.extMCP.frozenPlan.Rows[0], "pull")
	plan := app.extMCP.frozenPlan
	if plan == nil || plan.Blocked || len(plan.Rows) != 1 || plan.Rows[0].PulledSpec == nil {
		t.Fatalf("expected unblocked pull plan with frozen PulledSpec, got %+v", plan)
	}
	if plan.Rows[0].PulledSpec.URL != "https://user-scope-only.example.com/mcp" {
		t.Fatalf("P0-5 violation: pull from TargetClaudeUser froze wrong URL %q (must be user-scope-only)", plan.Rows[0].PulledSpec.URL)
	}
	if !strings.Contains(plan.Rows[0].BeforeSnippet, "managed-initial.example.com") ||
		!strings.Contains(plan.Rows[0].AfterSnippet, "user-scope-only.example.com") {
		t.Fatalf("pull diff must show before=managed and after=user-scope; before=%s after=%s",
			plan.Rows[0].BeforeSnippet, plan.Rows[0].AfterSnippet)
	}

	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply pull failed: %v", err)
	}
	gotShared := app.cfg.AI.ManagedMCPServers[0]
	if gotShared.URL != "https://user-scope-only.example.com/mcp" || gotShared.ManagedRev != 2 {
		t.Fatalf("P0-5 violation: pulled server got wrong URL or rev: %+v", gotShared)
	}

	// 2. Multi-row pull atomicity: row 1 valid, row 2 modified externally after preview ->
	// ZERO memory mutation and ZERO disk mutation for BOTH rows!
	for _, spec := range []struct{ name, url string }{
		{"pull-a", "https://pull-a-orig.example.com/mcp"},
		{"pull-b", "https://pull-b-orig.example.com/mcp"},
	} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = spec.name
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = spec.url
		if err := app.saveExternalMCPForm(); err != nil {
			t.Fatalf("save %s: %v", spec.name, err)
		}
	}
	srvA := app.cfg.AI.ManagedMCPServers[1]
	srvB := app.cfg.AI.ManagedMCPServers[2]
	cursorMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCursorUser, homeDir, projRoot)
	app.extMCP.stagedOps = []mcpconfig.StagedOp{
		{
			ID:         "op-pull-a",
			Action:     mcpconfig.ActionPull,
			ManagedID:  srvA.ID,
			ManagedRev: srvA.ManagedRev,
			TargetID:   claudeMeta.ID,
			FilePath:   claudeUserPath,
			RawName:    srvA.Name,
		},
		{
			ID:         "op-pull-b",
			Action:     mcpconfig.ActionPull,
			ManagedID:  srvB.ID,
			ManagedRev: srvB.ManagedRev,
			TargetID:   cursorMeta.ID,
			FilePath:   cursorPath,
			RawName:    srvB.Name,
		},
	}
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build multi-row pull preview: %v", err)
	}
	if app.extMCP.frozenPlan.Blocked {
		t.Fatalf("expected unblocked multi-row pull preview, got %+v", app.extMCP.frozenPlan.BlockReasons)
	}

	// Externally mutate cursorPath (row 2) after preview!
	writeTestFile(t, cursorPath, `{"mcpServers":{"pull-b":{"url":"https://mutated-after-preview.example.com/mcp"}}}`)
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected multi-row pull to fail when row 2 file changed externally")
	}

	// Verify ZERO partial update in memory OR settings.json!
	if app.cfg.AI.ManagedMCPServers[1].URL != "https://pull-a-orig.example.com/mcp" || app.cfg.AI.ManagedMCPServers[1].ManagedRev != 1 {
		t.Fatalf("row 1 mutated in memory despite row 2 failure: %+v", app.cfg.AI.ManagedMCPServers[1])
	}
	reloaded := config.Load(cfgPath)
	if reloaded.AI.ManagedMCPServers[1].URL != "https://pull-a-orig.example.com/mcp" || reloaded.AI.ManagedMCPServers[2].URL != "https://pull-b-orig.example.com/mcp" {
		t.Fatalf("multi-row pull failure left partial disk mutation: %+v", reloaded.AI.ManagedMCPServers)
	}

	// 3. P2-5: Mixed pull (srvA) + forward (srvB -> codex) where forward fails optimistic lock:
	// pull commits srvA and IMMEDIATELY removes srvA's pull op from stagedOps!
	codexMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCodexUser, homeDir, projRoot)
	app.extMCP.stagedOps = []mcpconfig.StagedOp{
		{
			ID:         "op-pull-a-ok",
			Action:     mcpconfig.ActionPull,
			ManagedID:  srvA.ID,
			ManagedRev: srvA.ManagedRev,
			TargetID:   claudeMeta.ID,
			FilePath:   claudeUserPath,
			RawName:    srvA.Name,
		},
		{
			ID:         "op-fwd-b-fail",
			Action:     mcpconfig.ActionUpsert,
			ManagedID:  srvB.ID,
			ManagedRev: srvB.ManagedRev,
			TargetID:   codexMeta.ID,
			FilePath:   codexPath,
			RawName:    srvB.Name,
		},
	}
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build mixed pull+forward preview: %v", err)
	}
	// Mutate codexPath externally so forward fails while pull succeeds.
	writeTestFile(t, codexPath, "[mcp_servers.other]\nurl = \"https://changed-codex.example.com/mcp\"\n")
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected forward apply on mutated codexPath to fail")
	}
	if app.cfg.AI.ManagedMCPServers[1].URL != "https://pull-a-disk.example.com/mcp" {
		t.Fatalf("expected srvA pull committed, got %+v", app.cfg.AI.ManagedMCPServers[1])
	}
	if len(app.extMCP.stagedOps) != 1 || app.extMCP.stagedOps[0].Action != mcpconfig.ActionUpsert {
		t.Fatalf("P2-5 violation: succeeded pull op must be removed from stagedOps even when forward fails, got %+v", app.extMCP.stagedOps)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestSettingsExternalMCPStrictRetryBindingAndFullBatchRollback verifies P0-6:
// - Retry uses BuildRetryPlanForBatch strictly from lastBatch's failed ops (never unrelated frozenPlan B!).
// - Blocked/unverified retry refuses WITHOUT wiping lastBatch=nil or unrelated drafts.
// - Ordinary failing apply (0 files touched) does NOT overwrite a previous rollbackable lastBatch.
// - Full rollback after retry undoes BOTH Attempt 0 (Claude) AND Attempt 1 (Codex)!
func TestSettingsExternalMCPStrictRetryBindingAndFullBatchRollback(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	claudePath := filepath.Join(homeDir, ".claude.json")
	codexPath := filepath.Join(homeDir, ".codex", "config.toml")
	origClaude := "{\n  \"mcpServers\": {\n    \"keep\": {\n      \"type\": \"http\",\n      \"url\": \"https://keep.example.com/mcp\"\n    }\n  }\n}\n"
	origCodex := "[mcp_servers.keep_codex]\nurl = \"https://keep-codex.example.com/mcp\"\n"
	writeTestFile(t, claudePath, origClaude)
	writeTestFile(t, codexPath, origCodex)

	// Create srv-a (for Batch A) and srv-b (for unrelated Preview B).
	for _, s := range []struct{ name, url string }{
		{"srv-a", "https://srv-a.example.com/mcp"},
		{"srv-b", "https://srv-b.example.com/mcp"},
	} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = s.name
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = s.url
		if err := app.saveExternalMCPForm(); err != nil {
			t.Fatalf("save %s: %v", s.name, err)
		}
	}
	srvA := app.cfg.AI.ManagedMCPServers[0]
	srvB := app.cfg.AI.ManagedMCPServers[1]

	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
	codexMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCodexUser, homeDir, projRoot)
	cursorMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCursorUser, homeDir, projRoot)

	// Stage Batch A: srv-a -> Claude + Codex.
	app.toggleExternalMCPMatrixCell(srvA, claudeMeta)
	app.toggleExternalMCPMatrixCell(srvA, codexMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build preview A: %v", err)
	}

	// Mutate codexPath externally right before apply so Claude SUCCEEDS and Codex FAILS!
	mutatedCodex := origCodex + "\n# external edit before attempt 0\n"
	writeTestFile(t, codexPath, mutatedCodex)

	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected partial failure on codexPath")
	}
	batchA := app.extMCP.lastBatch
	if batchA == nil || app.extMCP.lastBatchPlan == nil || len(batchA.Attempts) != 1 {
		t.Fatalf("expected Batch A recorded with lastBatchPlan, got batch=%+v plan=%+v", batchA, app.extMCP.lastBatchPlan)
	}
	if failed := app.failedFilesInLastBatch(); len(failed) != 1 || filepath.Base(failed[0]) != "config.toml" {
		t.Fatalf("expected only codexPath failed in Batch A, got %v", failed)
	}
	if evalCodex, err := filepath.EvalSymlinks(codexPath); err == nil {
		if got := app.failedFilesInLastBatch()[0]; filepath.Clean(got) != filepath.Clean(evalCodex) {
			t.Fatalf("failed file path mismatch: got %q want %q", got, evalCodex)
		}
	}

	// Build UNRELATED Preview B targeting the SAME codexPath for srv-b!
	app.invalidateExternalMCPStagedFor("")
	app.toggleExternalMCPMatrixCell(srvB, codexMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build unrelated preview B: %v", err)
	}
	planBID := app.extMCP.frozenPlan.PlanID

	// 1. If codexPath is broken (invalid TOML -> retry plan blocked), Retry MUST fail WITHOUT wiping lastBatch=nil!
	writeTestFile(t, codexPath, "this is [invalid toml = =")
	if err := app.retryFailedExternalMCPBatch(); err == nil {
		t.Fatalf("expected retry to fail on broken codex TOML")
	}
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA.BatchID {
		t.Fatalf("P0-6 violation: failed retry wiped or replaced lastBatch: %+v", app.extMCP.lastBatch)
	}
	if app.extMCP.frozenPlan == nil || app.extMCP.frozenPlan.PlanID != planBID {
		t.Fatalf("failed retry must preserve unrelated preview B intact")
	}

	// 2. Also verify FileApplyReplacedUnverified refuses automatic retry WITHOUT wiping lastBatch!
	unverifiedBackup := cloneApplyBatch(app.extMCP.lastBatch)
	app.extMCP.lastBatch.Attempts[0].Files[1].Status = mcpconfig.FileApplyReplacedUnverified
	if err := app.retryFailedExternalMCPBatch(); err == nil || !strings.Contains(err.Error(), "replaced_unverified") {
		t.Fatalf("expected replaced_unverified refusal, got %v", err)
	}
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA.BatchID {
		t.Fatalf("replaced_unverified refusal must preserve lastBatch")
	}
	app.extMCP.lastBatch = unverifiedBackup

	// 3. Ordinary failing apply (0 files touched) must NOT overwrite rollbackable Batch A!
	cursorPath := filepath.Join(homeDir, ".cursor", "mcp.json")
	writeTestFile(t, cursorPath, `{"mcpServers":{}}`)
	savedOps := append([]mcpconfig.StagedOp(nil), app.extMCP.stagedOps...)
	savedPlan := app.extMCP.frozenPlan
	app.extMCP.stagedOps = []mcpconfig.StagedOp{{
		ID:         "op-cursor-fail",
		Action:     mcpconfig.ActionUpsert,
		ManagedID:  srvB.ID,
		ManagedRev: srvB.ManagedRev,
		TargetID:   cursorMeta.ID,
		FilePath:   cursorPath,
		RawName:    srvB.Name,
	}}
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview cursor: %v", err)
	}
	writeTestFile(t, cursorPath, `{"mcpServers":{"x":{"url":"https://x.example.com/mcp"}}}`)
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected cursor apply to fail optimistic lock")
	}
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA.BatchID {
		t.Fatalf("ordinary 0-touch failed apply must NOT overwrite rollbackable Batch A! got %+v", app.extMCP.lastBatch)
	}
	app.extMCP.stagedOps = savedOps
	app.extMCP.frozenPlan = savedPlan

	// 4. Restore valid codexPath and retry Batch A while UNRELATED Preview B (srv-b) is STILL open!
	// Retry MUST execute ONLY srv-a (NOT srv-b!) and preserve unrelated Preview B!
	writeTestFile(t, codexPath, mutatedCodex)
	if err := app.retryFailedExternalMCPBatch(); err != nil {
		t.Fatalf("retryFailedExternalMCPBatch failed: %v", err)
	}
	codexData, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(codexData), "srv-a") || strings.Contains(string(codexData), "srv-b") {
		t.Fatalf("P0-6 violation: retry executed wrong server! codex.toml:\n%s", string(codexData))
	}
	if app.extMCP.frozenPlan == nil || app.extMCP.frozenPlan.PlanID != planBID {
		t.Fatalf("retry of Batch A must not wipe unrelated Preview B")
	}
	if len(app.extMCP.lastBatch.Attempts) != 2 {
		t.Fatalf("expected 2 attempts in Batch A after retry, got %d", len(app.extMCP.lastBatch.Attempts))
	}

	// 5. Full conditional rollback of Batch A undoes BOTH Attempt 0 (Claude) AND Attempt 1 (Codex)!
	rep, err := app.rollbackLastExternalMCPBatch()
	if err != nil {
		t.Fatalf("rollbackLastExternalMCPBatch: %v", err)
	}
	if rep == nil || len(rep.Files) != 2 {
		t.Fatalf("expected 2 rolled-back files, got %+v", rep)
	}
	for _, rf := range rep.Files {
		if rf.Status != mcpconfig.RollbackRestored {
			t.Fatalf("expected RollbackRestored for %s, got %+v", rf.FilePath, rf)
		}
	}
	restoredClaude, _ := os.ReadFile(claudePath)
	restoredCodex, _ := os.ReadFile(codexPath)
	if string(restoredClaude) != origClaude {
		t.Fatalf("Claude not restored to pre-batch bytes:\ngot:\n%s\nwant:\n%s", string(restoredClaude), origClaude)
	}
	if string(restoredCodex) != mutatedCodex {
		t.Fatalf("Codex not restored to pre-retry bytes:\ngot:\n%s\nwant:\n%s", string(restoredCodex), mutatedCodex)
	}
}

// TestSettingsExternalMCPNodeGranularNotifyApplyRollbackAndInbound verifies P0-7:
//   - Apply & Rollback invoke NotifyMCPConfigNodesChanged with exact mutated node names,
//     invalidating in-flight AuthOp on the modified node while preserving sibling node's AuthOp!
//   - Inbound install/uninstall notifies NotifyMCPConfigNodesChanged for "gode" and refreshes discovery.
func TestSettingsExternalMCPNodeGranularNotifyApplyRollbackAndInbound(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude binary")
	}
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	// Configure a fake Claude CLI backend so BeginMCPAuth can bind real AuthOps.
	fakeBin := filepath.Join(t.TempDir(), "fake-claude")
	writeTestFile(t, fakeBin, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(fakeBin, 0o755); err != nil {
		t.Fatalf("chmod fake-claude: %v", err)
	}

	cb := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
	app.ai.mgr.RegisterBackend(cb)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = cb.ID()
		s.BackendKind = ai.BackendClaudeCLI
	})

	// Seed two external MCP servers ("mutated-srv" and "sibling-srv") in the AI runtime snapshot
	// and start real in-flight AuthOps on BOTH.
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "mutated-srv", ai.MCPErrorOAuthExpired, "token expired", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "sibling-srv", ai.MCPErrorOAuthExpired, "token expired", nil)
	mutBinding1, _, _, err := app.ai.mgr.BeginMCPAuth(sess.ID, "mutated-srv", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth mutated-srv: %v", err)
	}
	sibBinding, _, _, err := app.ai.mgr.BeginMCPAuth(sess.ID, "sibling-srv", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth sibling-srv: %v", err)
	}

	// Pre-populate ~/.claude.json with both servers.
	claudePath := filepath.Join(homeDir, ".claude.json")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "mutated-srv": { "type": "http", "url": "https://old-mutated.example.com/mcp" },
    "sibling-srv": { "type": "http", "url": "https://sibling.example.com/mcp" }
  }
}`)
	app.refreshExternalMCPDiscovery()

	// Create managed "mutated-srv" with a new URL, explicitly overwrite ONLY "mutated-srv"!
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "mutated-srv"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://new-mutated.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save mutated-srv: %v", err)
	}
	mutSrv := app.cfg.AI.ManagedMCPServers[0]
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
	app.toggleExternalMCPMatrixCell(mutSrv, claudeMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview mutated-srv: %v", err)
	}
	app.setPreviewRowConflictDecision(app.extMCP.frozenPlan.Rows[0], "overwrite")
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply mutated-srv: %v", err)
	}

	// Check runtime snapshot: mutated-srv AuthOp MUST be invalidated (and CompleteMCPAuth returns ErrStaleMCPOpBinding),
	// while sibling-srv AuthOp MUST be preserved intact!
	findSrv := func(name string) ai.MCPServerStatus {
		snap := app.ai.mgr.MCPSnapshot(sess.ID)
		for _, s := range snap.Servers {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("server %q not found in snapshot", name)
		return ai.MCPServerStatus{}
	}
	mutAfterApply := findSrv("mutated-srv")
	sibAfterApply := findSrv("sibling-srv")
	if mutAfterApply.AuthOp != nil || mutAfterApply.ConfigRev == mutBinding1.ConfigRev || mutAfterApply.Status != ai.MCPStatusNeedsReload {
		t.Fatalf("apply must invalidate mutated-srv AuthOp & bump ConfigRev: %+v", mutAfterApply)
	}
	if _, _, staleErr := app.ai.mgr.CompleteMCPAuth(context.Background(), mutBinding1, 0, nil); !errors.Is(staleErr, ai.ErrStaleMCPOpBinding) {
		t.Fatalf("expected ErrStaleMCPOpBinding for mutated-srv after apply, got %v", staleErr)
	}
	if sibAfterApply.AuthOp == nil || sibAfterApply.AuthOp.OpSeq != sibBinding.OpSeq || sibAfterApply.ConfigRev != sibBinding.ConfigRev {
		t.Fatalf("apply must preserve untouched sibling-srv AuthOp: %+v", sibAfterApply)
	}

	// Re-arm AuthOp on mutated-srv, then Rollback -> mutated-srv invalidated again while sibling-srv STILL preserved!
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "mutated-srv", ai.MCPErrorOAuthExpired, "expired again", nil)
	mutBinding2, _, _, err := app.ai.mgr.BeginMCPAuth(sess.ID, "mutated-srv", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth mutated-srv #2: %v", err)
	}
	if _, err := app.rollbackLastExternalMCPBatch(); err != nil {
		t.Fatalf("rollbackLastExternalMCPBatch: %v", err)
	}
	mutAfterRB := findSrv("mutated-srv")
	sibAfterRB := findSrv("sibling-srv")
	if mutAfterRB.AuthOp != nil || mutAfterRB.ConfigRev == mutBinding2.ConfigRev {
		t.Fatalf("rollback must invalidate mutated-srv AuthOp & bump ConfigRev: %+v", mutAfterRB)
	}
	if sibAfterRB.AuthOp == nil || sibAfterRB.AuthOp.OpSeq != sibBinding.OpSeq {
		t.Fatalf("rollback must preserve untouched sibling-srv AuthOp: %+v", sibAfterRB)
	}
	// Sibling AuthOp can still complete cleanly!
	if _, _, compErr := app.ai.mgr.CompleteMCPAuth(context.Background(), sibBinding, 0, nil); compErr != nil {
		t.Fatalf("untouched sibling-srv CompleteMCPAuth should succeed, got %v", compErr)
	}

	// Inbound install/uninstall notifies NotifyMCPConfigNodesChanged for "gode" and refreshes discovery.
	app.extMCP.discoveredNodes = nil
	app.extMCP.discoveryLoaded = false
	path, err := app.installMCPConfig("claude")
	if err != nil {
		t.Fatalf("installMCPConfig(claude): %v", err)
	}
	app.notifyInboundMCPConfigMutated("claude", path, false)
	if !app.extMCP.discoveryLoaded {
		t.Fatalf("expected inbound install notification to refresh local discovery")
	}
	foundGode := false
	for _, n := range app.extMCP.discoveredNodes {
		if n.RawName == "gode" && n.TargetID == mcpconfig.TargetClaudeUser {
			foundGode = true
			break
		}
	}
	if !foundGode {
		t.Fatalf("expected gode entry discovered after inbound install refresh, got %+v", app.extMCP.discoveredNodes)
	}
}

// TestSettingsExternalMCPWorkspaceSwitchInvalidationAndServerJump verifies the two
// inter-worker methods: openExternalMCPSettingsForServer & invalidateExternalMCPForWorkspaceSwitch.
func TestSettingsExternalMCPWorkspaceSwitchInvalidationAndServerJump(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	// Setup project STDIO server (using safe ${ENV_VAR}) and copy it into managed catalog.
	projMCPPath := filepath.Join(projRoot, ".mcp.json")
	writeTestFile(t, projMCPPath, `{
  "mcpServers": {
    "proj-runner": {
      "command": "node",
      "args": ["scripts/mcp.js"],
      "env": { "API_TOKEN": "${PROJ_TOKEN}", "MODE": "dev" }
    }
  }
}`)
	claudePath := filepath.Join(homeDir, ".claude.json")
	writeTestFile(t, claudePath, `{"mcpServers":{"local-only-srv":{"type":"http","url":"https://local.example.com/mcp"}}}`)
	app.refreshExternalMCPDiscovery()

	var projNode mcpconfig.DiscoveredNode
	for _, n := range app.extMCP.discoveredNodes {
		if n.RawName == "proj-runner" {
			projNode = n
			break
		}
	}
	managedProj, err := app.copyDiscoveredNodeToManaged(projNode)
	if err != nil {
		t.Fatalf("copyDiscoveredNodeToManaged: %v", err)
	}

	// Stage BOTH global (Claude User -> needs P0-6 promotion confirm) AND project (.mcp.json) ops.
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
	projMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, projRoot)
	app.toggleExternalMCPMatrixCell(managedProj, claudeMeta)
	app.stageExternalMCPRemove(managedProj, projMeta, &projNode)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build preview: %v", err)
	}
	// Confirm P0-6 promotion on the Claude User row.
	for _, r := range app.extMCP.frozenPlan.Rows {
		if r.RequiresPromoteConfirm {
			if err := app.confirmPreviewRowPromotion(r.OpID, r.ManagedRev, r.TargetID); err != nil {
				t.Fatalf("confirmPreviewRowPromotion: %v", err)
			}
		}
	}
	// Also record a project-scoped lastBatch to verify workspace switch clears it.
	app.extMCP.lastBatch = &mcpconfig.ApplyBatch{
		BatchID: "batch-proj",
		Attempts: []mcpconfig.ApplyAttempt{{
			Files: []mcpconfig.FileApplyRecord{{
				FilePath:      projMCPPath,
				TargetIDs:     []mcpconfig.TargetID{mcpconfig.TargetClaudeProject},
				RejectSymlink: true,
				Status:        mcpconfig.FileApplySucceeded,
			}},
		}},
	}
	app.extMCP.lastBatchPlan = app.extMCP.frozenPlan

	// Start an async discovery before workspace switch to verify stale callback is discarded!
	uiCallbacks := make(chan func(), 16)
	app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
	app.refreshExternalMCPDiscoveryAsync()

	genBefore := app.extMCP.workspaceGen
	app.invalidateExternalMCPForWorkspaceSwitch()

	if app.extMCP.workspaceGen != genBefore+1 {
		t.Fatalf("expected workspaceGen incremented, got %d -> %d", genBefore, app.extMCP.workspaceGen)
	}
	if app.extMCP.frozenPlan != nil || app.extMCP.previewOpen {
		t.Fatalf("workspace switch must clear frozenPlan and close preview")
	}
	if app.extMCP.discoveryLoaded || app.extMCP.discovering {
		t.Fatalf("workspace switch must clear discovery cache and discovering flag")
	}
	if app.extMCP.lastBatch != nil || app.extMCP.lastBatchPlan != nil {
		t.Fatalf("workspace switch must clear project-scoped lastBatch & lastBatchPlan")
	}
	// Only global staged op remains, and its prior P0-6 promotion confirmation MUST be cleared!
	if len(app.extMCP.stagedOps) != 1 || app.extMCP.stagedOps[0].TargetID != mcpconfig.TargetClaudeUser || app.extMCP.stagedOps[0].PromoteConfirmed {
		t.Fatalf("workspace switch must drop project staged ops and reset promotion confirms, got %+v", app.extMCP.stagedOps)
	}

	// Drain the stale pre-switch discovery callback -> MUST be ignored!
	select {
	case fn := <-uiCallbacks:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatalf("expected pre-switch discovery callback to arrive")
	}
	if app.extMCP.discoveryLoaded || len(app.extMCP.discoveredNodes) != 0 {
		t.Fatalf("stale discovery result from before workspace switch polluted new workspace!")
	}
	app.testPostUIHook = nil

	// Test openExternalMCPSettingsForServer for a MANAGED server -> opens Hub + edit form!
	app.ai.popover = "mcp"
	app.openExternalMCPSettingsForServer("proj-runner")
	if !app.settingsOpen || app.settingsPage != "mcp" || app.ai.popover != "" {
		t.Fatalf("expected settings opened to mcp and popover closed: open=%v page=%q pop=%q",
			app.settingsOpen, app.settingsPage, app.ai.popover)
	}
	if app.extMCP.activeTab != "hub" || !app.extMCP.formOpen || app.extMCP.draftName != "proj-runner" {
		t.Fatalf("expected managed server jump to open Hub edit form, got tab=%q formOpen=%v draftName=%q",
			app.extMCP.activeTab, app.extMCP.formOpen, app.extMCP.draftName)
	}

	// Test openExternalMCPSettingsForServer for an UNMANAGED local server -> opens Local tab + triggers discovery!
	app.extMCP.discoveryLoaded = false
	app.openExternalMCPSettingsForServer("local-only-srv")
	if app.extMCP.activeTab != "local" || app.extMCP.formOpen || app.extMCP.focusedServerName != "local-only-srv" {
		t.Fatalf("expected unmanaged server jump to open Local tab focused on local-only-srv, got tab=%q formOpen=%v focused=%q",
			app.extMCP.activeTab, app.extMCP.formOpen, app.extMCP.focusedServerName)
	}
	if !app.extMCP.discoveryLoaded {
		t.Fatalf("expected unmanaged server jump to trigger discovery")
	}
}

// TestSettingsExternalMCPMatrixPromoteApplyRollbackAndUIButtons keeps end-to-end coverage
// of P0-6 promotion confirmation, Codex SSE unsupported badge, synced click guard,
// P0-4 legacy secret preview blocking, 0-diff idempotent notice, and UI button clicks.
func TestSettingsExternalMCPMatrixPromoteApplyRollbackAndUIButtons(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	projMCPPath := filepath.Join(projRoot, ".mcp.json")
	writeTestFile(t, projMCPPath, `{
  "mcpServers": {
    "proj-runner": {
      "command": "node",
      "args": ["scripts/mcp.js", "--workspace", "/tmp/my workspace path"],
      "env": {
        "API_TOKEN": "${PROJ_PROMOTE_TOKEN}",
        "MODE": "dev"
      }
    }
  }
}`)
	claudeUserPath := filepath.Join(homeDir, ".claude.json")
	origClaudeContent := "{\n  \"mcpServers\": {\n    \"existing-keep\": {\n      \"type\": \"http\",\n      \"url\": \"https://keep.example.com/mcp\"\n    }\n  }\n}\n"
	writeTestFile(t, claudeUserPath, origClaudeContent)

	app.refreshExternalMCPDiscovery()

	// P2-3: Preview with 0 staged ops explicitly states "当前无待办变更" (never claims 0-diff idempotent!).
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("buildExternalMCPPreview empty: %v", err)
	}
	if !strings.Contains(app.extMCP.previewNotice, "当前无待办变更") || strings.Contains(app.extMCP.previewNotice, "幂等") {
		t.Fatalf("empty preview must say 当前无待办变更 and never 幂等, got %q", app.extMCP.previewNotice)
	}

	var projNode mcpconfig.DiscoveredNode
	for _, n := range app.extMCP.discoveredNodes {
		if n.RawName == "proj-runner" && n.TargetID == mcpconfig.TargetClaudeProject {
			projNode = n
			break
		}
	}
	managedProj, err := app.copyDiscoveredNodeToManaged(projNode)
	if err != nil {
		t.Fatalf("copyDiscoveredNodeToManaged: %v", err)
	}

	// Add an SSE server to verify Codex "⊘ 不支持 SSE" matrix cell (shared TargetSupportsTransport!).
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "sse-feed"
	app.extMCP.draftTransport = mcpconfig.TransportSSE
	app.extMCP.draftURL = "https://feed.example.com/sse"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save sse-feed: %v", err)
	}

	app.extMCP.activeTab = "hub"
	tt := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(10).Children(func() {
				app.settingsExternalMCPSection(c, p)
			})
		})
	}, 900, 1800)
	tt.Frame()
	if !tt.HasText("Codex 用户: ⊘ 不支持 SSE") {
		t.Fatalf("expected Codex SSE unsupported badge; texts=%v", tt.Texts())
	}

	// Stage proj-runner -> Claude User (global target -> triggers P0-6 secondary confirmation gate!).
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
	app.toggleExternalMCPMatrixCell(managedProj, claudeMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("buildExternalMCPPreview: %v", err)
	}
	plan := app.extMCP.frozenPlan
	if plan == nil || !plan.Blocked || plan.PendingConfirms != 1 || plan.Rows[0].Status != mcpconfig.RowNeedsConfirm {
		t.Fatalf("expected plan blocked with 1 pending P0-6 confirm, got %+v", plan)
	}
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("apply must fail while P0-6 promotion confirmation is pending")
	}
	if err := app.confirmPreviewRowPromotion(plan.Rows[0].OpID, plan.Rows[0].ManagedRev, plan.Rows[0].TargetID); err != nil {
		t.Fatalf("confirmPreviewRowPromotion: %v", err)
	}
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("applyExternalMCPPreview: %v", err)
	}

	// Matrix cell now reports Synced; clicking Synced NEVER deletes it!
	st, phys := app.externalMCPTargetCellState(managedProj, claudeMeta)
	if st != extCellSynced || phys == nil {
		t.Fatalf("expected extCellSynced after apply, got %v", st)
	}
	app.toggleExternalMCPMatrixCell(managedProj, claudeMeta)
	if len(app.extMCP.stagedOps) != 0 || !strings.Contains(app.extMCP.statusMsg, "×") {
		t.Fatalf("clicking synced cell must never stage removal; ops=%+v msg=%q", app.extMCP.stagedOps, app.extMCP.statusMsg)
	}

	// Rollback restores ~/.claude.json to exact pre-batch bytes.
	rep, err := app.rollbackLastExternalMCPBatch()
	if err != nil || rep == nil || len(rep.Files) != 1 || rep.Files[0].Status != mcpconfig.RollbackRestored {
		t.Fatalf("rollback failed: rep=%+v err=%v", rep, err)
	}
	restoredBytes, _ := os.ReadFile(claudeUserPath)
	if string(restoredBytes) != origClaudeContent {
		t.Fatalf("restored claude.json mismatch:\ngot:\n%s\nwant:\n%s", string(restoredBytes), origClaudeContent)
	}

	// P0-4 preview gate: even if a legacy in-memory managed server has plaintext credentials,
	// distributing to Project .mcp.json blocks it with zero plaintext leakage!
	legacySecretSrv := mcpconfig.ManagedServer{
		ID:         "legacy-sec",
		ManagedRev: 1,
		ServerSpec: mcpconfig.ServerSpec{
			Name:      "legacy-secret-api",
			Transport: mcpconfig.TransportHTTP,
			AuthMode:  mcpconfig.AuthHeader,
			URL:       "https://api.example.com/mcp",
			Headers:   map[string]string{"Authorization": "Bearer LEGACY_RAW_SECRET_XYZ"},
		},
	}
	app.cfg.AI.ManagedMCPServers = append(app.cfg.AI.ManagedMCPServers, legacySecretSrv)
	projMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, projRoot)
	app.toggleExternalMCPMatrixCell(legacySecretSrv, projMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview legacy secret: %v", err)
	}
	if !app.extMCP.frozenPlan.Blocked || len(app.extMCP.frozenPlan.Rows[0].CredentialIssues) == 0 {
		t.Fatalf("expected P0-4 credential whitelist block on project .mcp.json")
	}
	tt.Frame()
	txt := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(txt, "凭据安全白名单拦截") || strings.Contains(txt, "LEGACY_RAW_SECRET_XYZ") {
		t.Fatalf("P0-4 preview failed or leaked secret")
	}

	// P2-3: Idempotent 0-diff verification when staged upsert already matches disk!
	app.invalidateExternalMCPStagedFor("")
	writeTestFile(t, filepath.Join(homeDir, ".cursor", "mcp.json"), `{
  "mcpServers": {
    "idempotent-srv": { "url": "https://idem.example.com/mcp" }
  }
}`)
	app.cfg.AI.ManagedMCPServers = app.cfg.AI.ManagedMCPServers[:len(app.cfg.AI.ManagedMCPServers)-1] // remove legacy secret before save
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "idempotent-srv"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://idem.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save idempotent-srv: %v", err)
	}
	idemSrv := app.cfg.AI.ManagedMCPServers[len(app.cfg.AI.ManagedMCPServers)-1]
	cursorMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCursorUser, homeDir, projRoot)
	app.extMCP.stagedOps = []mcpconfig.StagedOp{{
		ID:         "op-idem",
		Action:     mcpconfig.ActionUpsert,
		ManagedID:  idemSrv.ID,
		ManagedRev: idemSrv.ManagedRev,
		TargetID:   cursorMeta.ID,
		FilePath:   cursorMeta.ConfigPath,
		RawName:    idemSrv.Name,
	}}
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview idempotent: %v", err)
	}
	if app.extMCP.frozenPlan.Blocked || app.extMCP.frozenPlan.HasChanges || !strings.Contains(app.extMCP.previewNotice, "已核对 0 差异（幂等）") {
		t.Fatalf("expected unblocked 0-diff idempotent notice, got plan=%+v notice=%q", app.extMCP.frozenPlan, app.extMCP.previewNotice)
	}

	// Verify interactive UI button click opens Add Managed MCP form cleanly.
	tt.Frame()
	if err := tt.Click("+ 新增托管 MCP"); err != nil {
		t.Fatalf("click + 新增托管 MCP: %v", err)
	}
	tt.Frame()
	if !app.extMCP.formOpen || !tt.HasText("保存托管配置") {
		t.Fatalf("expected add form to open on button click")
	}
}

// TestSettingsExternalMCPAsyncOffUIThreadFlowAndBusyGuard verifies P1-3:
// Preview, Apply, Retry, and Rollback execute off the UI thread via postUI with a
// busy guard preventing duplicate submits.
func TestSettingsExternalMCPAsyncOffUIThreadFlowAndBusyGuard(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)
	uiCallbacks := make(chan func(), 32)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	claudePath := filepath.Join(homeDir, ".claude.json")
	origClaude := "{\n  \"mcpServers\": {}\n}\n"
	writeTestFile(t, claudePath, origClaude)

	app.openNewExternalMCPForm()
	app.extMCP.draftName = "async-srv"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://async.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save async-srv: %v", err)
	}
	srv := app.cfg.AI.ManagedMCPServers[0]
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
	app.toggleExternalMCPMatrixCell(srv, claudeMeta)

	// 1. Async preview + busy guard blocks duplicate trigger.
	app.triggerBuildExternalMCPPreview()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true while async preview is running")
	}
	seqBefore := app.extMCP.opSeq
	app.triggerBuildExternalMCPPreview()
	if app.extMCP.opSeq != seqBefore {
		t.Fatalf("busy guard must reject duplicate preview submit")
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if app.extMCP.frozenPlan == nil || !app.extMCP.previewOpen {
		t.Fatalf("expected frozenPlan published via postUI")
	}

	// 2. Async apply -> writes file & refreshes discovery off the UI thread.
	app.triggerApplyExternalMCPPreview()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true while async apply is running")
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if app.extMCP.lastBatch == nil {
		t.Fatalf("expected lastBatch published after async apply")
	}
	if data, _ := os.ReadFile(claudePath); !strings.Contains(string(data), "async-srv") {
		t.Fatalf("async apply did not write async-srv: %s", string(data))
	}

	// 3. Async conditional rollback -> restores original file off the UI thread.
	app.triggerRollbackLastExternalMCPBatch()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true while async rollback is running")
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if app.extMCP.lastRollback == nil || len(app.extMCP.lastRollback.Files) != 1 || app.extMCP.lastRollback.Files[0].Status != mcpconfig.RollbackRestored {
		t.Fatalf("expected async rollback restored, got %+v", app.extMCP.lastRollback)
	}
	if data, _ := os.ReadFile(claudePath); string(data) != origClaude {
		t.Fatalf("async rollback did not restore exact original file")
	}
}

// TestSettingsExternalMCPR1RetryTargetChangedRevokesDecisionAndNoOpCloseout verifies R1:
//   - If a failed remove target's content changes externally (A -> B), retry refuses to delete B,
//     preserves B on disk and lastBatch for rollback, surfaces retryReviewPlan with masked diff of B,
//     and allows staging a fresh new preview from disk.
//   - Same for explicit overwrite: external change A -> B revokes old AllowOverwrite decision.
//   - If the failed target already satisfies the desired state (already removed / already matches),
//     retry closes out cleanly via RowNoOp / FileApplyNoOp without error or unnecessary rewrite.
func TestSettingsExternalMCPR1RetryTargetChangedRevokesDecisionAndNoOpCloseout(t *testing.T) {
	t.Parallel()
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)

	claudePath := filepath.Join(homeDir, ".claude.json")
	codexPath := filepath.Join(homeDir, ".codex", "config.toml")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://url-a.example.com/mcp" }
  }
}`)
	writeTestFile(t, codexPath, "[mcp_servers.keep]\nurl = \"https://keep.example.com/mcp\"\n")
	app.refreshExternalMCPDiscovery()

	app.openNewExternalMCPForm()
	app.extMCP.draftName = "demo"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://managed-m.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save demo: %v", err)
	}
	demoSrv := app.cfg.AI.ManagedMCPServers[0]
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
	codexMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCodexUser, homeDir, projRoot)

	// 1. REMOVE case: stage demo removal from Claude + demo upsert to Codex.
	_, claudePhys := app.externalMCPTargetCellState(demoSrv, claudeMeta)
	if claudePhys == nil {
		t.Fatalf("expected discovered demo node in claude user config")
	}
	app.stageExternalMCPRemove(demoSrv, claudeMeta, claudePhys)
	app.toggleExternalMCPMatrixCell(demoSrv, codexMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build remove+upsert preview: %v", err)
	}
	// Mutate Claude's demo entry externally from URL A -> URL B before first apply!
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://url-b-edited.example.com/mcp" }
  }
}`)
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected partial failure on modified claudePath")
	}
	batchID := app.extMCP.lastBatch.BatchID

	// Retry MUST refuse to delete URL B, preserve URL B on disk, preserve lastBatch,
	// and populate retryReviewPlan showing URL B!
	if err := app.retryFailedExternalMCPBatch(); err == nil {
		t.Fatalf("R1 violation: retry deleted/overwrote externally changed demo entry")
	}
	afterDisk, _ := os.ReadFile(claudePath)
	if !strings.Contains(string(afterDisk), "https://url-b-edited.example.com/mcp") {
		t.Fatalf("R1 violation: URL B was lost on retry: %s", string(afterDisk))
	}
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchID {
		t.Fatalf("R1 violation: blocked retry must preserve lastBatch history")
	}
	if app.extMCP.retryReviewPlan == nil || len(app.extMCP.retryReviewPlan.Rows) != 1 ||
		!strings.Contains(app.extMCP.retryReviewPlan.Rows[0].BeforeSnippet, "url-b-edited.example.com") {
		t.Fatalf("expected retryReviewPlan showing URL B diff, got %+v", app.extMCP.retryReviewPlan)
	}

	// Render batch section and verify the re-confirmation card displays URL B and action button.
	app.extMCP.activeTab = "hub"
	tt := ui.NewTester(func(c *ui.Context) {
		p := app.activePalette(c)
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(10).Children(func() {
				app.settingsExternalMCPSection(c, p)
			})
		})
	}, 960, 1600)
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "重试前需重新确认") || !strings.Contains(joined, "url-b-edited.example.com") {
		t.Fatalf("expected R1 retry review card with URL B in UI, got:\n%s", joined)
	}

	// Clicking "按当前磁盘内容生成新预览" builds a fresh preview for URL B while preserving lastBatch!
	if err := tt.Click("按当前磁盘内容生成新预览"); err != nil {
		t.Fatalf("click 按当前磁盘内容生成新预览: %v", err)
	}
	if app.extMCP.retryReviewPlan != nil || app.extMCP.frozenPlan == nil || !app.extMCP.previewOpen {
		t.Fatalf("expected fresh frozenPlan opened from retry review, plan=%+v open=%v", app.extMCP.frozenPlan, app.extMCP.previewOpen)
	}
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchID {
		t.Fatalf("staging new preview from retry review must preserve old lastBatch until applied")
	}

	// 2. EXPLICIT OVERWRITE case: externally change URL A -> URL B -> retry revokes AllowOverwrite!
	app.invalidateExternalMCPStagedFor("")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://url-a.example.com/mcp" }
  }
}`)
	app.refreshExternalMCPDiscovery()
	app.toggleExternalMCPMatrixCell(demoSrv, claudeMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview overwrite: %v", err)
	}
	app.setPreviewRowConflictDecision(app.extMCP.frozenPlan.Rows[0], "overwrite")
	if app.extMCP.frozenPlan.Blocked || !app.extMCP.frozenPlan.Rows[0].AllowOverwrite {
		t.Fatalf("expected explicit overwrite row ready before mutation")
	}
	// Mutate demo from URL A -> URL B on disk.
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://url-b-overwrite-guard.example.com/mcp" }
  }
}`)
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected overwrite apply to fail on modified claudePath")
	}
	// Reset lastBatch so this failed overwrite batch is the active retryable batch.
	// Wait: apply failed with 0 files touched; create a 2-file batch where codex succeeds and claude fails!
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://url-a.example.com/mcp" }
  }
}`)
	writeTestFile(t, codexPath, "[mcp_servers.keep]\nurl = \"https://keep.example.com/mcp\"\n")
	app.invalidateExternalMCPStagedFor("")
	app.extMCP.lastBatch = nil
	app.extMCP.lastBatchPlan = nil
	app.refreshExternalMCPDiscovery()
	app.toggleExternalMCPMatrixCell(demoSrv, claudeMeta)
	app.toggleExternalMCPMatrixCell(demoSrv, codexMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview 2-file overwrite: %v", err)
	}
	for _, r := range app.extMCP.frozenPlan.Rows {
		if r.TargetID == mcpconfig.TargetClaudeUser {
			app.setPreviewRowConflictDecision(r, "overwrite")
			break
		}
	}
	// Mutate Claude demo entry externally to URL B2 -> Codex succeeds, Claude fails.
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://url-b2-keep.example.com/mcp" }
  }
}`)
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("expected partial failure on mutated claudePath")
	}
	if err := app.retryFailedExternalMCPBatch(); err == nil {
		t.Fatalf("R1 violation: overwrite retry must refuse when target changed to URL B2")
	}
	if raw, _ := os.ReadFile(claudePath); !strings.Contains(string(raw), "url-b2-keep.example.com") {
		t.Fatalf("R1 violation: URL B2 overwritten on retry: %s", string(raw))
	}
	if app.extMCP.retryReviewPlan == nil || !app.extMCP.retryReviewPlan.Blocked || app.extMCP.retryReviewPlan.Rows[0].AllowOverwrite {
		t.Fatalf("expected retryReviewPlan to revoke AllowOverwrite, got %+v", app.extMCP.retryReviewPlan)
	}

	// 3. NO-OP CLOSEOUT case: external editor already wrote the exact desired URL -> retry closes out cleanly!
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "demo": { "type": "http", "url": "https://managed-m.example.com/mcp" }
  }
}`)
	if err := app.retryFailedExternalMCPBatch(); err != nil {
		t.Fatalf("R1 violation: already-satisfied target should close out cleanly via RowNoOp, got err=%v", err)
	}
	if len(app.extMCP.lastBatch.FailedOpIDs) != 0 {
		t.Fatalf("expected FailedOpIDs cleared on RowNoOp closeout, got %v", app.extMCP.lastBatch.FailedOpIDs)
	}
	if !strings.Contains(app.extMCP.statusMsg, "无需重试") {
		t.Fatalf("expected no-op closeout status message, got %q", app.extMCP.statusMsg)
	}
}

// TestSettingsExternalMCPR2AsyncPreviewStaleRevocationCommittedOpCleanupAndWorkspaceBatchRetention verifies R2:
//   - Revoking a staged removal while an async preview is in flight causes the delayed preview callback
//     to be discarded so the old plan can never publish or execute.
//   - Appending a new staged op during async apply preserves the new op while removing only committed OpIDs.
//   - Switching workspaces mid-flight archives the completed batch under its originating workspace root
//     so switching back restores it for inspection and conditional rollback.
func TestSettingsExternalMCPR2AsyncPreviewStaleRevocationCommittedOpCleanupAndWorkspaceBatchRetention(t *testing.T) {
	t.Parallel()
	app, homeDir, rootA, _ := newExternalMCPTestApp(t)
	rootB := t.TempDir()

	uiCallbacks := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	claudePath := filepath.Join(homeDir, ".claude.json")
	cursorPath := filepath.Join(homeDir, ".cursor", "mcp.json")
	projAMCPPath := filepath.Join(rootA, ".mcp.json")
	writeTestFile(t, claudePath, `{"mcpServers":{"srv-r2":{"type":"http","url":"https://r2.example.com/mcp"}}}`)
	writeTestFile(t, cursorPath, `{"mcpServers":{}}`)
	writeTestFile(t, projAMCPPath, `{"mcpServers":{}}`)

	app.openNewExternalMCPForm()
	app.extMCP.draftName = "srv-r2"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://r2.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save srv-r2: %v", err)
	}
	srv := app.cfg.AI.ManagedMCPServers[0]
	app.refreshExternalMCPDiscovery()

	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
	cursorMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCursorUser, homeDir, rootA)
	projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

	// 1. Stale async preview after revoking staged removal:
	_, phys := app.externalMCPTargetCellState(srv, claudeMeta)
	app.stageExternalMCPRemove(srv, claudeMeta, phys)
	app.triggerBuildExternalMCPPreview()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during async preview")
	}
	// Revoke the staged removal BEFORE delivering the delayed preview callback!
	app.toggleExternalMCPMatrixCell(srv, claudeMeta)
	if len(app.extMCP.stagedOps) != 0 {
		t.Fatalf("expected staged removal canceled, got %+v", app.extMCP.stagedOps)
	}
	// Deliver the delayed preview callback -> MUST discard stale plan!
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if app.extMCP.frozenPlan != nil || app.extMCP.previewOpen {
		t.Fatalf("R2 violation: revoked preview re-published! plan=%+v open=%v", app.extMCP.frozenPlan, app.extMCP.previewOpen)
	}
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatalf("R2 violation: stale/nil plan must not be executable")
	}

	// 2. Committed-OpID cleanup during async apply preserves a newly appended staged op!
	app.toggleExternalMCPMatrixCell(srv, cursorMeta)
	app.triggerBuildExternalMCPPreview()
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy && app.extMCP.frozenPlan != nil })

	// Start async apply for cursorMeta, then append a new staged op for projAMeta mid-flight!
	app.triggerApplyExternalMCPPreview()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during async apply")
	}
	app.toggleExternalMCPMatrixCell(srv, projAMeta)
	if len(app.extMCP.stagedOps) != 2 {
		t.Fatalf("expected 2 staged ops mid-flight, got %+v", app.extMCP.stagedOps)
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if len(app.extMCP.stagedOps) != 1 || app.extMCP.stagedOps[0].TargetID != mcpconfig.TargetClaudeProject {
		t.Fatalf("R2 violation: committed apply wiped newly appended staged op! got %+v", app.extMCP.stagedOps)
	}

	// 3. Mid-flight workspace switch preserves completed batch under originating workspace root!
	app.triggerBuildExternalMCPPreview()
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy && app.extMCP.frozenPlan != nil })
	app.triggerApplyExternalMCPPreview()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during project apply")
	}
	// Switch to rootB BEFORE the rootA apply callback is delivered!
	app.switchWorkspace(rootB)
	if app.extMCP.lastBatch != nil {
		t.Fatalf("expected rootB fresh view to have no visible rootA batch")
	}
	// Wait for rootA's apply callback to arrive and drain it.
	deadline := time.After(5 * time.Second)
	for {
		b, _ := app.externalMCPBatchForWorkspace(rootA)
		if b != nil && b.BatchID != "" {
			if len(b.Attempts) > 0 && len(b.Attempts[0].Files) > 0 && strings.HasSuffix(b.Attempts[0].Files[0].FilePath, ".mcp.json") {
				break
			}
		}
		select {
		case fn := <-uiCallbacks:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for rootA apply batch to be archived after workspace switch")
		}
	}
	if app.extMCP.lastBatch != nil {
		t.Fatalf("rootA mid-flight completion must not pollute rootB visible lastBatch")
	}

	// Switch BACK to rootA -> rootA's completed batch MUST be restored and rollbackable!
	app.switchWorkspace(rootA)
	if app.extMCP.lastBatch == nil || len(app.extMCP.lastBatch.Attempts) == 0 {
		t.Fatalf("R2 violation: switching back to rootA lost completed apply batch")
	}
	rep, err := app.rollbackLastExternalMCPBatch()
	if err != nil || rep == nil || len(rep.Files) != 1 || rep.Files[0].Status != mcpconfig.RollbackRestored {
		t.Fatalf("expected restored rootA batch to roll back cleanly: rep=%+v err=%v", rep, err)
	}
}

// TestSettingsExternalMCPR3ConcurrentWindowsNoClobberOutOfOrderBroadcastAndUnknownFields verifies R3 & P2-3:
//   - Two windows reading the same initial catalog with paused broadcasts both insert distinct
//     servers -> BOTH survive on disk AND unknown top-level / ai.* JSON fields survive intact.
//   - Concurrent edits to the same server fail the stale window with ErrManagedMCPVersionConflict
//     while keeping its form & draft intact.
//   - Out-of-order catalog broadcasts (verOld < verNew) are strictly ignored.
//   - Ordinary persistSettings() / setClaudeAutoCompact interleaved with pull never clobbers catalog.
//   - Off-UI triggerSaveExternalMCPForm / triggerCopyDiscoveredNodeToManaged / triggerDeleteManagedMCPServer
//     execute via postUI with busy guard.
func TestSettingsExternalMCPR3ConcurrentWindowsNoClobberOutOfOrderBroadcastAndUnknownFields(t *testing.T) {
	appA, homeDir, projRootA, cfgPath := newExternalMCPTestApp(t)
	writeTestFile(t, cfgPath, `{
  "theme": "dark",
  "custom_unknown_top_level": {"keep": true, "version": 9},
  "ai": {
    "custom_unknown_ai_field": "preserve-me",
    "managed_mcp_servers": [
      {
        "id": "mcp-init-1",
        "managed_rev": 1,
        "origin_label": "Gode",
        "name": "init-srv",
        "transport": "http",
        "url": "https://init.example.com/mcp"
      }
    ]
  }
}`)
	appA.cfg = config.Load(cfgPath)

	engB, err := engine.New(t.TempDir(), "winB-r3")
	if err != nil {
		t.Fatalf("engine.New winB: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })
	appB := NewApp(engB, "WinB-R3", cfgPath)
	cleanupTestApp(t, appB)
	appB.mcpHomeDirOverride = homeDir
	appB.cfg = config.Load(cfgPath)

	// Pause broadcasts on both windows by queuing postUI callbacks.
	cbA := make(chan func(), 32)
	cbB := make(chan func(), 32)
	appA.testPostUIHook = func(fn func()) { cbA <- fn }
	appB.testPostUIHook = func(fn func()) { cbB <- fn }
	t.Cleanup(func() {
		appA.winClosed.Store(true)
		appB.winClosed.Store(true)
		appA.testPostUIHook = nil
		appB.testPostUIHook = nil
	})

	keyA := new(mygo.Window)
	keyB := new(mygo.Window)
	winRegMu.Lock()
	if windowApps == nil {
		windowApps = map[*mygo.Window]*App{}
	}
	windowApps[keyA] = appA
	windowApps[keyB] = appB
	winRegMu.Unlock()
	t.Cleanup(func() {
		winRegMu.Lock()
		delete(windowApps, keyA)
		delete(windowApps, keyB)
		winRegMu.Unlock()
	})

	// 1. Concurrent distinct inserts with paused broadcasts -> BOTH survive on disk!
	appA.openNewExternalMCPForm()
	appA.extMCP.draftName = "from-win-a"
	appA.extMCP.draftTransport = mcpconfig.TransportHTTP
	appA.extMCP.draftURL = "https://wina.example.com/mcp"
	if err := appA.saveExternalMCPForm(); err != nil {
		t.Fatalf("appA save from-win-a: %v", err)
	}
	appB.openNewExternalMCPForm()
	appB.extMCP.draftName = "from-win-b"
	appB.extMCP.draftTransport = mcpconfig.TransportHTTP
	appB.extMCP.draftURL = "https://winb.example.com/mcp"
	if err := appB.saveExternalMCPForm(); err != nil {
		t.Fatalf("appB save from-win-b: %v", err)
	}

	reloaded := config.Load(cfgPath)
	if len(reloaded.AI.ManagedMCPServers) != 3 {
		t.Fatalf("R3 violation: expected all 3 servers on disk, got %+v", reloaded.AI.ManagedMCPServers)
	}
	// Verify unknown top-level & ai.* JSON fields survived intact!
	rawDisk, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(rawDisk), `"custom_unknown_top_level"`) || !strings.Contains(string(rawDisk), `"custom_unknown_ai_field"`) {
		t.Fatalf("R3 violation: unknown JSON fields lost on managed save:\n%s", string(rawDisk))
	}

	// 2. Out-of-order broadcast rejection: deliver verNew (from appB) before verOld (from appA)!
	// Right now cbB has appA's older broadcast (2 servers), while appB already applied verNew (3 servers).
	for len(cbB) > 0 {
		fn := <-cbB
		fn()
	}
	if len(appB.cfg.AI.ManagedMCPServers) != 3 {
		t.Fatalf("R3 violation: stale older broadcast overwrote appB's newer 3-server catalog: %+v", appB.cfg.AI.ManagedMCPServers)
	}
	// Drain appA's queue so appA catches up to 3 servers too.
	for len(cbA) > 0 {
		fn := <-cbA
		fn()
	}
	if len(appA.cfg.AI.ManagedMCPServers) != 3 {
		t.Fatalf("expected appA to receive newer 3-server broadcast, got %+v", appA.cfg.AI.ManagedMCPServers)
	}

	// 3. Concurrent edit conflict on the same record (init-srv rev 1):
	appA.openEditExternalMCPForm(appA.cfg.AI.ManagedMCPServers[0])
	appB.openEditExternalMCPForm(appB.cfg.AI.ManagedMCPServers[0])
	appA.extMCP.draftURL = "https://init-v2-a.example.com/mcp"
	if err := appA.saveExternalMCPForm(); err != nil {
		t.Fatalf("appA edit init-srv: %v", err)
	}
	// Before appB processes appA's broadcast, appB attempts to save rev 1 -> MUST conflict & preserve draft!
	appB.extMCP.draftURL = "https://init-v2-b-draft.example.com/mcp"
	editErr := appB.saveExternalMCPForm()
	if !errors.Is(editErr, config.ErrManagedMCPVersionConflict) {
		t.Fatalf("R3 violation: expected ErrManagedMCPVersionConflict, got %v", editErr)
	}
	if !appB.extMCP.formOpen || appB.extMCP.draftURL != "https://init-v2-b-draft.example.com/mcp" {
		t.Fatalf("R3 violation: conflict must preserve user draft open: open=%v draft=%q", appB.extMCP.formOpen, appB.extMCP.draftURL)
	}
	if got := config.Load(cfgPath).AI.ManagedMCPServers[0].URL; got != "https://init-v2-a.example.com/mcp" {
		t.Fatalf("disk init-srv overwritten despite version conflict: %q", got)
	}

	// 4. Ordinary preference save + reverse pull interleaving preserves unknown fields & pulled server!
	for len(cbB) > 0 {
		(<-cbB)()
	}
	claudePath := filepath.Join(homeDir, ".claude.json")
	writeTestFile(t, claudePath, `{"mcpServers":{"init-srv":{"type":"http","url":"https://init-pulled.example.com/mcp"}}}`)
	appA.refreshExternalMCPDiscovery()
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRootA)
	appA.toggleExternalMCPMatrixCell(appA.cfg.AI.ManagedMCPServers[0], claudeMeta)
	if err := appA.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview pull: %v", err)
	}
	appA.setPreviewRowConflictDecision(appA.extMCP.frozenPlan.Rows[0], "pull")
	drainPostUICallbacks(t, cbA, func() bool { return !appA.extMCP.busy && appA.extMCP.frozenPlan != nil })
	if err := appA.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply pull: %v", err)
	}
	// Window B saves ordinary settings (Theme + ClaudeAutoCompact) with stale ManagedMCPServers in memory!
	appB.cfg.Theme = "light"
	appB.persistSettings()
	appB.setClaudeAutoCompact("claude-sonnet-4", "auto")

	reloadedAfterPrefs := config.Load(cfgPath)
	if reloadedAfterPrefs.Theme != "light" || reloadedAfterPrefs.AI.ClaudeAutoCompact["claude-sonnet-4"] != "auto" {
		t.Fatalf("ordinary prefs not saved: theme=%q compact=%+v", reloadedAfterPrefs.Theme, reloadedAfterPrefs.AI.ClaudeAutoCompact)
	}
	if reloadedAfterPrefs.AI.ManagedMCPServers[0].URL != "https://init-pulled.example.com/mcp" {
		t.Fatalf("R3 violation: ordinary settings save clobbered pulled managed server: %+v", reloadedAfterPrefs.AI.ManagedMCPServers[0])
	}
	rawDiskAfterPrefs, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(rawDiskAfterPrefs), `"custom_unknown_top_level"`) || !strings.Contains(string(rawDiskAfterPrefs), `"custom_unknown_ai_field"`) {
		t.Fatalf("R3 violation: SavePreservingManagedMCP dropped unknown JSON fields:\n%s", string(rawDiskAfterPrefs))
	}

	// 5. P2-3 Off-UI triggerSaveExternalMCPForm / triggerCopyDiscoveredNodeToManaged / triggerDeleteManagedMCPServer
	appA.openNewExternalMCPForm()
	appA.extMCP.draftName = "async-crud-srv"
	appA.extMCP.draftTransport = mcpconfig.TransportHTTP
	appA.extMCP.draftURL = "https://async-crud.example.com/mcp"
	appA.triggerSaveExternalMCPForm()
	if !appA.extMCP.busy {
		t.Fatalf("expected busy=true during async triggerSaveExternalMCPForm")
	}
	drainPostUICallbacks(t, cbA, func() bool { return !appA.extMCP.busy })
	created := appA.findManagedMCPByName("async-crud-srv")
	if created == nil {
		t.Fatalf("expected async-crud-srv saved off UI thread")
	}
	appA.triggerDeleteManagedMCPServer(created.ID)
	if !appA.extMCP.busy {
		t.Fatalf("expected busy=true during async triggerDeleteManagedMCPServer")
	}
	drainPostUICallbacks(t, cbA, func() bool { return !appA.extMCP.busy })
	if appA.findManagedMCPByName("async-crud-srv") != nil {
		t.Fatalf("expected async-crud-srv deleted off UI thread")
	}
}

// TestSettingsExternalMCPR7CrossWindowNotifyAndP2SourceAwareDeepLink verifies R7 & P2-2:
//   - User-level config changes from Window A invalidate Window B's user-scoped AuthOp across windows,
//     while preserving Window B's project-overridden AuthOp for a same-named server.
//   - Removing the project override in Window B invalidates that server's AuthOp as user scope re-emerges.
//   - openExternalMCPSettingsForSource focuses the exact (name, configPath, scope) physical node on Local tab
//     instead of jumping to a same-named managed hub entry, and regular openSettings("mcp") clears focus.
func TestSettingsExternalMCPR7CrossWindowNotifyAndP2SourceAwareDeepLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude binary")
	}
	appA, homeDir, rootA, cfgPath := newExternalMCPTestApp(t)
	rootB := t.TempDir()

	engB, err := engine.New(rootB, "winB-r7")
	if err != nil {
		t.Fatalf("engine.New winB: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })
	appB := NewApp(engB, "WinB-R7", cfgPath)
	cleanupTestApp(t, appB)
	appB.mcpHomeDirOverride = homeDir
	appB.extMCP.backupDirOverride = filepath.Join(t.TempDir(), "bkp-b")

	keyA := new(mygo.Window)
	keyB := new(mygo.Window)
	winRegMu.Lock()
	if windowApps == nil {
		windowApps = map[*mygo.Window]*App{}
	}
	windowApps[keyA] = appA
	windowApps[keyB] = appB
	winRegMu.Unlock()
	t.Cleanup(func() {
		winRegMu.Lock()
		delete(windowApps, keyA)
		delete(windowApps, keyB)
		winRegMu.Unlock()
	})

	fakeBin := filepath.Join(t.TempDir(), "fake-claude")
	writeTestFile(t, fakeBin, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(fakeBin, 0o755); err != nil {
		t.Fatalf("chmod fake-claude: %v", err)
	}
	for _, a := range []*App{appA, appB} {
		cb := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
		a.ai.mgr.RegisterBackend(cb)
		sess := a.ensureActiveAISession()
		a.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
			s.BackendID = cb.ID()
			s.BackendKind = ai.BackendClaudeCLI
		})
	}

	// Setup shared ~/.claude.json (user: shared-srv + user-only-srv) and rootB/.mcp.json (project override: shared-srv).
	claudePath := filepath.Join(homeDir, ".claude.json")
	projBMCPPath := filepath.Join(rootB, ".mcp.json")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "shared-srv": { "type": "http", "url": "https://user-shared-v1.example.com/mcp" },
    "user-only-srv": { "type": "http", "url": "https://user-only-v1.example.com/mcp" }
  }
}`)
	writeTestFile(t, projBMCPPath, `{
  "mcpServers": {
    "shared-srv": { "type": "http", "url": "https://proj-b-shared.example.com/mcp" }
  }
}`)

	// Seed static MCP snapshots in Window B using homeDir so scopes/paths are real!
	t.Setenv("HOME", homeDir)
	sessB := appB.ensureActiveAISession()
	if _, err := appB.ai.mgr.RefreshMCPStatus(context.Background(), sessB.ID); err != nil {
		t.Fatalf("winB RefreshMCPStatus: %v", err)
	}
	appB.ai.mgr.RecordMCPAuthIncident(sessB.ID, "shared-srv", ai.MCPErrorOAuthExpired, "expired", nil)
	appB.ai.mgr.RecordMCPAuthIncident(sessB.ID, "user-only-srv", ai.MCPErrorOAuthExpired, "expired", nil)
	sharedBindB, _, _, err := appB.ai.mgr.BeginMCPAuth(sessB.ID, "shared-srv", false)
	if err != nil {
		t.Fatalf("winB BeginMCPAuth shared-srv: %v", err)
	}
	userOnlyBindB, _, _, err := appB.ai.mgr.BeginMCPAuth(sessB.ID, "user-only-srv", false)
	if err != nil {
		t.Fatalf("winB BeginMCPAuth user-only-srv: %v", err)
	}

	// Window A updates BOTH shared-srv and user-only-srv in ~/.claude.json!
	appA.refreshExternalMCPDiscovery()
	for _, spec := range []struct{ name, url string }{
		{"shared-srv", "https://user-shared-v2.example.com/mcp"},
		{"user-only-srv", "https://user-only-v2.example.com/mcp"},
	} {
		appA.openNewExternalMCPForm()
		appA.extMCP.draftName = spec.name
		appA.extMCP.draftTransport = mcpconfig.TransportHTTP
		appA.extMCP.draftURL = spec.url
		if err := appA.saveExternalMCPForm(); err != nil {
			t.Fatalf("appA save %s: %v", spec.name, err)
		}
	}
	claudeMetaA, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
	for _, srv := range appA.cfg.AI.ManagedMCPServers {
		appA.toggleExternalMCPMatrixCell(srv, claudeMetaA)
	}
	if err := appA.buildExternalMCPPreview(); err != nil {
		t.Fatalf("appA preview: %v", err)
	}
	for _, r := range append([]mcpconfig.PreviewRow(nil), appA.extMCP.frozenPlan.Rows...) {
		appA.setPreviewRowConflictDecision(r, "overwrite")
	}
	if err := appA.applyExternalMCPPreview(); err != nil {
		t.Fatalf("appA apply user overwrite: %v", err)
	}

	findSrvB := func(name string) ai.MCPServerStatus {
		snap := appB.ai.mgr.MCPSnapshot(sessB.ID)
		for _, s := range snap.Servers {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("server %q not found in winB snapshot", name)
		return ai.MCPServerStatus{}
	}

	// Window B's user-only-srv AuthOp MUST be invalidated across windows!
	userOnlyAfter := findSrvB("user-only-srv")
	if userOnlyAfter.AuthOp != nil || userOnlyAfter.ConfigRev == userOnlyBindB.ConfigRev {
		t.Fatalf("R7 violation: Window A user edit did not invalidate Window B user-only-srv AuthOp: %+v", userOnlyAfter)
	}
	// Window B's shared-srv AuthOp MUST be preserved because rootB/.mcp.json (project) shadows user scope!
	sharedAfter := findSrvB("shared-srv")
	if sharedAfter.AuthOp == nil || sharedAfter.AuthOp.OpSeq != sharedBindB.OpSeq {
		t.Fatalf("R7 violation: shadowed user edit canceled Window B project-overridden shared-srv AuthOp: %+v", sharedAfter)
	}

	// Now Window B removes shared-srv from rootB/.mcp.json -> Window B's shared-srv AuthOp MUST be invalidated!
	appB.cfg = config.Load(cfgPath)
	appB.refreshExternalMCPDiscovery()
	projMetaB, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootB)
	sharedManaged := appB.findManagedMCPByName("shared-srv")
	_, projPhysB := appB.externalMCPTargetCellState(*sharedManaged, projMetaB)
	if projPhysB == nil {
		t.Fatalf("expected project shared-srv discovered in winB")
	}
	appB.stageExternalMCPRemove(*sharedManaged, projMetaB, projPhysB)
	if err := appB.buildExternalMCPPreview(); err != nil {
		t.Fatalf("winB preview remove: %v", err)
	}
	if err := appB.applyExternalMCPPreview(); err != nil {
		t.Fatalf("winB apply project remove: %v", err)
	}
	sharedAfterProjRemove := findSrvB("shared-srv")
	if sharedAfterProjRemove.AuthOp != nil || sharedAfterProjRemove.ConfigRev == sharedBindB.ConfigRev {
		t.Fatalf("R7 violation: removing project override must invalidate shared-srv AuthOp as user scope re-emerges: %+v", sharedAfterProjRemove)
	}
	// F5 end-to-end: after project removal, Window B resolves shared-srv back to user scope
	// (keeping NeedsReload), and a subsequent user-scope edit from Window A invalidates Window B!
	if sharedAfterProjRemove.Scope != "user" || sharedAfterProjRemove.Status != ai.MCPStatusNeedsReload {
		t.Fatalf("F5 violation: expected shared-srv resolved to user fallback with NeedsReload, got %+v", sharedAfterProjRemove)
	}
	appB.ai.mgr.RecordMCPAuthIncident(sessB.ID, "shared-srv", ai.MCPErrorOAuthExpired, "expired-user-fallback", nil)
	sharedUserBindB, _, _, err := appB.ai.mgr.BeginMCPAuth(sessB.ID, "shared-srv", false)
	if err != nil {
		t.Fatalf("winB BeginMCPAuth shared-srv after user fallback: %v", err)
	}
	// Window A updates shared-srv again in ~/.claude.json (user scope) -> Window B must now invalidate!
	appA.cfg = config.Load(cfgPath)
	sharedManagedA := appA.findManagedMCPByName("shared-srv")
	appA.openEditExternalMCPForm(*sharedManagedA)
	appA.extMCP.draftURL = "https://user-shared-v3.example.com/mcp"
	if err := appA.saveExternalMCPForm(); err != nil {
		t.Fatalf("appA edit shared-srv v3: %v", err)
	}
	appA.refreshExternalMCPDiscovery()
	appA.toggleExternalMCPMatrixCell(*appA.findManagedMCPByName("shared-srv"), claudeMetaA)
	if err := appA.buildExternalMCPPreview(); err != nil {
		t.Fatalf("appA preview shared-srv v3: %v", err)
	}
	appA.setPreviewRowConflictDecision(appA.extMCP.frozenPlan.Rows[0], "overwrite")
	if err := appA.applyExternalMCPPreview(); err != nil {
		t.Fatalf("appA apply shared-srv v3: %v", err)
	}
	sharedAfterUserV3 := findSrvB("shared-srv")
	if sharedAfterUserV3.AuthOp != nil || sharedAfterUserV3.ConfigRev == sharedUserBindB.ConfigRev {
		t.Fatalf("F5 violation: subsequent user edit after project removal did not invalidate Window B shared-srv: %+v", sharedAfterUserV3)
	}

	// P2-2: Source-aware deep-link opens Local tab focused on exact (name, configPath, scope),
	// even when a same-named managed server exists in Hub, prefers exact case over fold,
	// and openSettings("mcp") clears focus!
	writeTestFile(t, projBMCPPath, `{
  "mcpServers": {
    "shared-srv": {"type": "http", "url": "https://proj-b-focus.example.com/mcp"},
    "DevOps": {"type": "http", "url": "https://devops-upper.example.com/mcp"},
    "devops": {"type": "http", "url": "https://devops-lower.example.com/mcp"}
  }
}`)
	appB.openExternalMCPSettingsForSource("shared-srv", projBMCPPath, "project")
	if appB.extMCP.activeTab != "local" || appB.extMCP.formOpen {
		t.Fatalf("P2-2 violation: source-aware jump must open Local tab without blindly opening Hub form: tab=%q form=%v",
			appB.extMCP.activeTab, appB.extMCP.formOpen)
	}
	matchedProj := 0
	matchedUser := 0
	for _, n := range appB.extMCP.discoveredNodes {
		if n.RawName != "shared-srv" {
			continue
		}
		if appB.discoveredNodeMatchesFocus(n) {
			if n.Scope == mcpconfig.ScopeProject {
				matchedProj++
			} else {
				matchedUser++
			}
		}
	}
	if matchedProj != 1 || matchedUser != 0 {
		t.Fatalf("P2-2 violation: focus must match ONLY project shared-srv (proj=%d user=%d)", matchedProj, matchedUser)
	}

	appB.openExternalMCPSettingsForSource("DevOps", projBMCPPath, "project")
	matchedExact := 0
	matchedFold := 0
	for _, n := range appB.extMCP.discoveredNodes {
		if !appB.discoveredNodeMatchesFocus(n) {
			continue
		}
		if n.RawName == "DevOps" {
			matchedExact++
		} else {
			matchedFold++
		}
	}
	if matchedExact != 1 || matchedFold != 0 {
		t.Fatalf("P2-2 violation: focus must prefer exact-case DevOps over fold devops (exact=%d fold=%d)", matchedExact, matchedFold)
	}

	// Regular openSettings("mcp") clears stale focus metadata!
	appB.openSettings("mcp")
	if appB.extMCP.focusedServerName != "" || appB.extMCP.focusedConfigPath != "" || appB.extMCP.focusedScope != "" {
		t.Fatalf("regular openSettings(mcp) must clear stale focus state: name=%q path=%q scope=%q",
			appB.extMCP.focusedServerName, appB.extMCP.focusedConfigPath, appB.extMCP.focusedScope)
	}
}

// TestSettingsExternalMCPF2FastWorkspaceBounceSyncsNewerBatchAndRollback verifies F2:
//   - On rootA, batch A1 completes, then async apply A2 starts.
//   - Before A2's callback drains, user switches rootA -> rootB -> rootA (temporarily restoring A1).
//   - When A2 completes, visible lastBatch immediately re-syncs to A2 (instead of staying on A1).
//   - Subsequent workspace switches (rootA -> rootB -> rootA) NEVER allow A1 to overwrite A2 in archive,
//     and rolling back on rootA cleanly rolls back A2 while keeping A1 intact.
func TestSettingsExternalMCPF2FastWorkspaceBounceSyncsNewerBatchAndRollback(t *testing.T) {
	t.Parallel()
	app, homeDir, rootA, _ := newExternalMCPTestApp(t)
	rootB := t.TempDir()

	uiCallbacks := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	projAMCPPath := filepath.Join(rootA, ".mcp.json")
	writeTestFile(t, projAMCPPath, `{"mcpServers":{}}`)

	for _, spec := range []struct{ name, url string }{
		{"srv-a1", "https://a1.example.com/mcp"},
		{"srv-a2", "https://a2.example.com/mcp"},
	} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = spec.name
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = spec.url
		if err := app.saveExternalMCPForm(); err != nil {
			t.Fatalf("save %s: %v", spec.name, err)
		}
	}
	srvA1 := app.cfg.AI.ManagedMCPServers[0]
	srvA2 := app.cfg.AI.ManagedMCPServers[1]
	projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

	// 1. Complete Batch A1 on rootA.
	app.toggleExternalMCPMatrixCell(srvA1, projAMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A1: %v", err)
	}
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply A1: %v", err)
	}
	if app.extMCP.lastBatch == nil {
		t.Fatalf("expected Batch A1 recorded")
	}
	batchA1ID := app.extMCP.lastBatch.BatchID

	// 2. Stage & launch async Batch A2 on rootA.
	app.toggleExternalMCPMatrixCell(srvA2, projAMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A2: %v", err)
	}
	app.triggerApplyExternalMCPPreview()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during async apply A2")
	}

	// 3. Before draining A2's callback, fast-bounce rootA -> rootB -> rootA!
	app.switchWorkspace(rootB)
	app.switchWorkspace(rootA)
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA1ID {
		t.Fatalf("expected A1 temporarily restored right after fast bounce, got %+v", app.extMCP.lastBatch)
	}

	// 4. Drain A2's callback -> visible lastBatch MUST immediately sync to A2!
	deadline := time.After(5 * time.Second)
	for app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID == batchA1ID {
		select {
		case fn := <-uiCallbacks:
			fn()
		case <-deadline:
			t.Fatalf("F2 violation: visible lastBatch stayed stuck on A1 (%q) after A2 completed", batchA1ID)
		}
	}
	batchA2ID := app.extMCP.lastBatch.BatchID
	if batchA2ID == "" || batchA2ID == batchA1ID {
		t.Fatalf("expected distinct newer batchA2ID, got %q", batchA2ID)
	}

	// 5. Switch rootA -> rootB -> rootA again -> A2 MUST remain preserved (A1 must never overwrite A2)!
	app.switchWorkspace(rootB)
	app.switchWorkspace(rootA)
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA2ID {
		t.Fatalf("F2 violation: subsequent bounce lost A2 (%q), got %+v", batchA2ID, app.extMCP.lastBatch)
	}
	if archivedBatch, _ := app.externalMCPBatchForWorkspace(rootA); archivedBatch == nil || archivedBatch.BatchID != batchA2ID {
		t.Fatalf("F2 violation: archived rootA batch lost A2 (%q), got %+v", batchA2ID, archivedBatch)
	}

	// 6. Rolling back on rootA cleanly undoes A2 (removes srv-a2) while preserving A1 (keeps srv-a1)!
	rep, err := app.rollbackLastExternalMCPBatch()
	if err != nil || rep == nil || len(rep.Files) != 1 || rep.Files[0].Status != mcpconfig.RollbackRestored {
		t.Fatalf("expected A2 rollback restored cleanly, rep=%+v err=%v", rep, err)
	}
	raw, _ := os.ReadFile(projAMCPPath)
	if !strings.Contains(string(raw), "srv-a1") || strings.Contains(string(raw), "srv-a2") {
		t.Fatalf("expected A2 rollback to remove srv-a2 and keep srv-a1, got:\n%s", string(raw))
	}
}

// TestSettingsExternalMCPF3AsyncSaveCallbackFencesNewFormAndInFlightDraftEdits verifies F3:
//   - Switching workspaces & opening a brand-new form while an async save is in flight
//     adopts the persisted server globally WITHOUT closing or clobbering the new form.
//   - Editing the draft mid-flight prevents the delayed save callback from closing/wiping the edited draft.
//   - A delayed save error from an older form session does NOT bleed formError into a newly opened form.
func TestSettingsExternalMCPF3AsyncSaveCallbackFencesNewFormAndInFlightDraftEdits(t *testing.T) {
	t.Parallel()
	app, _, _, cfgPath := newExternalMCPTestApp(t)
	rootB := t.TempDir()

	uiCallbacks := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	// Subtest 1: Workspace switch + brand-new form opened before async save callback arrives.
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "srv-from-a"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://from-a.example.com/mcp"
	app.triggerSaveExternalMCPForm()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during async save")
	}

	app.switchWorkspace(rootB)
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "brand-new-draft-b"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://draft-b.example.com/mcp"

	drainPostUICallbacks(t, uiCallbacks, func() bool {
		return app.findManagedMCPByName("srv-from-a") != nil
	})
	if !app.extMCP.formOpen || app.extMCP.draftName != "brand-new-draft-b" || app.extMCP.draftURL != "https://draft-b.example.com/mcp" {
		t.Fatalf("F3 violation: stale save callback closed or clobbered new form: open=%v name=%q url=%q",
			app.extMCP.formOpen, app.extMCP.draftName, app.extMCP.draftURL)
	}
	if app.extMCP.formError != "" {
		t.Fatalf("unexpected formError on new form: %q", app.extMCP.formError)
	}

	// Subtest 2: Editing the active draft mid-flight prevents callback from closing/wiping the new edits.
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "srv-v1"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://v1.example.com/mcp"
	app.triggerSaveExternalMCPForm()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during async save #2")
	}
	// User edits URL while save is still in flight!
	app.extMCP.draftURL = "https://v1-edited-midflight.example.com/mcp"
	drainPostUICallbacks(t, uiCallbacks, func() bool {
		return !app.extMCP.busy && app.findManagedMCPByName("srv-v1") != nil
	})
	if got := app.findManagedMCPByName("srv-v1"); got == nil || got.URL != "https://v1.example.com/mcp" {
		t.Fatalf("expected srv-v1 persisted with submitted URL, got %+v", got)
	}
	if !app.extMCP.formOpen || app.extMCP.draftURL != "https://v1-edited-midflight.example.com/mcp" {
		t.Fatalf("F3 violation: delayed save callback closed form or lost mid-flight edit: open=%v url=%q",
			app.extMCP.formOpen, app.extMCP.draftURL)
	}

	// Subtest 3: Stale conflict error from an older edit session must NOT bleed into a newly opened form.
	v1 := app.findManagedMCPByName("srv-v1")
	app.openEditExternalMCPForm(*v1)
	app.extMCP.draftURL = "https://v1-stale-edit.example.com/mcp"
	// Bump srv-v1 on disk directly so the upcoming async edit fails with ErrManagedMCPVersionConflict.
	bumped := v1.Clone()
	bumped.URL = "https://v1-other-window.example.com/mcp"
	if _, _, err := config.UpsertManagedMCPServer(cfgPath, bumped, v1.ManagedRev); err != nil {
		t.Fatalf("bump srv-v1 on disk: %v", err)
	}
	app.triggerSaveExternalMCPForm()
	// Before the conflict error callback runs, user opens a fresh new form!
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "fresh-form-after-conflict"
	app.extMCP.draftURL = "https://fresh.example.com/mcp"
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if !app.extMCP.formOpen || app.extMCP.draftName != "fresh-form-after-conflict" || app.extMCP.formError != "" || app.extMCP.statusErr != "" {
		t.Fatalf("F3/G3 violation: stale conflict error polluted newly opened form: open=%v name=%q formErr=%q statusErr=%q",
			app.extMCP.formOpen, app.extMCP.draftName, app.extMCP.formError, app.extMCP.statusErr)
	}
}

// TestSettingsExternalMCPG2OutOfOrderApplyAndRollbackDoNotClobberNewerDiscovery verifies G2:
//   - If batch A2 completes disk work before A3, bounces A->B->A, A3 completes and publishes first,
//     and delayed callback A2 arrives out-of-order: A2 is rejected from archive (lastBatch stays A3),
//     A2's stale bundled discRes MUST NOT overwrite A3's discovery list or bump discoverSeq for old data,
//     and a fresh rescan reconciles discovery & matrix with true disk state.
//   - Same for a delayed rollback of an older BatchID arriving after a newer batch A4 completed.
func TestSettingsExternalMCPG2OutOfOrderApplyAndRollbackDoNotClobberNewerDiscovery(t *testing.T) {
	t.Parallel()
	app, homeDir, rootA, _ := newExternalMCPTestApp(t)
	rootB := t.TempDir()

	uiCallbacks := make(chan func(), 64)
	app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	projAMCPPath := filepath.Join(rootA, ".mcp.json")
	writeTestFile(t, projAMCPPath, `{"mcpServers":{}}`)

	for _, spec := range []struct{ name, url string }{
		{"srv-g2-a2", "https://g2-a2.example.com/mcp"},
		{"srv-g2-a3", "https://g2-a3.example.com/mcp"},
		{"srv-g2-a4", "https://g2-a4.example.com/mcp"},
	} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = spec.name
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = spec.url
		if err := app.saveExternalMCPForm(); err != nil {
			t.Fatalf("save %s: %v", spec.name, err)
		}
	}
	srvA2 := app.cfg.AI.ManagedMCPServers[0]
	srvA3 := app.cfg.AI.ManagedMCPServers[1]
	srvA4 := app.cfg.AI.ManagedMCPServers[2]
	projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

	hasDiscovered := func(name string) bool {
		for _, n := range app.extMCP.discoveredNodes {
			if n.RawName == name && n.TargetID == mcpconfig.TargetClaudeProject {
				return true
			}
		}
		return false
	}

	// 1. Launch A2 on rootA; wait until its callback arrives in uiCallbacks, capture it WITHOUT running!
	app.toggleExternalMCPMatrixCell(srvA2, projAMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A2: %v", err)
	}
	app.triggerApplyExternalMCPPreview()
	var cbA2 func()
	select {
	case cbA2 = <-uiCallbacks:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A2 callback")
	}

	// 2. Bounce rootA -> rootB -> rootA, then stage & complete A3 FIRST!
	app.switchWorkspace(rootB)
	app.switchWorkspace(rootA)
	app.refreshExternalMCPDiscovery()
	app.toggleExternalMCPMatrixCell(srvA3, projAMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A3: %v", err)
	}
	app.triggerApplyExternalMCPPreview()
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy && app.extMCP.lastBatch != nil })
	batchA3ID := app.extMCP.lastBatch.BatchID
	if !hasDiscovered("srv-g2-a3") {
		t.Fatalf("expected srv-g2-a3 discovered after A3 completed")
	}
	if st, _ := app.externalMCPTargetCellState(srvA3, projAMeta); st != extCellSynced {
		t.Fatalf("expected srv-g2-a3 synced after A3, got %v", st)
	}

	// 3. Now deliver stale delayed cbA2 (whose bundled discRes predated A3)!
	cbA2()
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA3ID {
		t.Fatalf("G2 violation: delayed A2 overwrote newer batch A3 (%q): %+v", batchA3ID, app.extMCP.lastBatch)
	}
	if !hasDiscovered("srv-g2-a3") {
		t.Fatalf("G2 violation: delayed A2 overwrote newer discovery list and dropped srv-g2-a3!")
	}
	// Drain the reconciliation re-scan triggered because disk write order was uncertain.
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering })
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA3ID {
		t.Fatalf("G2 violation: reconciliation scan lost batch A3")
	}
	if !hasDiscovered("srv-g2-a2") || !hasDiscovered("srv-g2-a3") {
		t.Fatalf("G2 violation: discovery after reconciliation does not match disk: %+v", app.extMCP.discoveredNodes)
	}
	if st, _ := app.externalMCPTargetCellState(srvA3, projAMeta); st != extCellSynced {
		t.Fatalf("G2 violation: matrix cell for srv-g2-a3 drifted from disk: %v", st)
	}

	// 4. Delayed Rollback of older batch A3 arriving AFTER newer batch A4 completed:
	//    Launch async rollback of A3, capture its callback WITHOUT running it.
	app.triggerRollbackLastExternalMCPBatch()
	var cbRB3 func()
	select {
	case cbRB3 = <-uiCallbacks:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A3 rollback callback")
	}
	// Bounce rootA -> rootB -> rootA, complete newer batch A4!
	app.switchWorkspace(rootB)
	app.switchWorkspace(rootA)
	app.refreshExternalMCPDiscovery()
	app.toggleExternalMCPMatrixCell(srvA4, projAMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A4: %v", err)
	}
	app.triggerApplyExternalMCPPreview()
	drainPostUICallbacks(t, uiCallbacks, func() bool {
		return !app.extMCP.busy && app.extMCP.lastBatch != nil && app.extMCP.lastBatch.BatchID != batchA3ID
	})
	batchA4ID := app.extMCP.lastBatch.BatchID
	if !hasDiscovered("srv-g2-a4") {
		t.Fatalf("expected srv-g2-a4 discovered after A4")
	}

	// Deliver stale delayed rollback callback for A3 -> MUST NOT overwrite A4 or drop srv-g2-a4!
	cbRB3()
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA4ID {
		t.Fatalf("G2 violation: stale rollback of A3 replaced newer batch A4 (%q): %+v", batchA4ID, app.extMCP.lastBatch)
	}
	if app.extMCP.lastRollback != nil {
		t.Fatalf("G2 violation: stale rollback report for A3 attached onto newer batch A4: %+v", app.extMCP.lastRollback)
	}
	if !hasDiscovered("srv-g2-a4") {
		t.Fatalf("G2 violation: stale rollback callback clobbered discovery and dropped srv-g2-a4!")
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering })
	if !hasDiscovered("srv-g2-a4") {
		t.Fatalf("G2 violation: post-reconciliation discovery lost srv-g2-a4")
	}
}

// TestSettingsExternalMCPG3MidFlightDraftRebindsForDirectResaveAndFencesPreview verifies G3:
//   - Editing an Add form mid-flight preserves the second edit AND re-binds editingID/editingRev
//     so saving a second time directly updates the single record to URL B (no duplicate-name error).
//   - Editing an Edit form mid-flight preserves the edit AND re-binds editingRev so saving a
//     second time directly updates the record (no stale-revision error).
//   - Stale Edit and Delete callbacks arriving after switching workspaces do NOT wipe an unrelated
//     frozen preview open in the destination workspace.
func TestSettingsExternalMCPG3MidFlightDraftRebindsForDirectResaveAndFencesPreview(t *testing.T) {
	t.Parallel()
	app, homeDir, rootA, cfgPath := newExternalMCPTestApp(t)
	rootB := t.TempDir()

	uiCallbacks := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	// 1. Add form: submit URL A -> edit to URL B mid-flight -> drain -> immediately save again!
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "srv-g3"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://url-a.example.com/mcp"
	app.triggerSaveExternalMCPForm()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during Add save #1")
	}
	app.extMCP.draftURL = "https://url-b.example.com/mcp"
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if !app.extMCP.formOpen || app.extMCP.draftURL != "https://url-b.example.com/mcp" || app.extMCP.editingID == "" || app.extMCP.editingRev != 1 || app.extMCP.formError != "" {
		t.Fatalf("G3 violation: Add mid-flight edit must stay open and re-bind ID/rev=1: open=%v url=%q id=%q rev=%d err=%q",
			app.extMCP.formOpen, app.extMCP.draftURL, app.extMCP.editingID, app.extMCP.editingRev, app.extMCP.formError)
	}
	// Second save directly from the still-open form (WITHOUT reopening!).
	app.triggerSaveExternalMCPForm()
	if !app.extMCP.busy {
		t.Fatalf("G3 violation: second save on re-bound Add draft failed pre-validation: formErr=%q", app.extMCP.formError)
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if app.extMCP.formOpen || app.extMCP.formError != "" {
		t.Fatalf("expected second save to close cleanly, open=%v formErr=%q", app.extMCP.formOpen, app.extMCP.formError)
	}
	diskAfterAdd := config.Load(cfgPath).AI.ManagedMCPServers
	if len(diskAfterAdd) != 1 || diskAfterAdd[0].Name != "srv-g3" || diskAfterAdd[0].URL != "https://url-b.example.com/mcp" || diskAfterAdd[0].ManagedRev != 2 {
		t.Fatalf("G3 violation: expected single srv-g3 at url-b rev=2 on disk, got %+v", diskAfterAdd)
	}

	// 2. Edit form: submit URL C -> edit to URL D mid-flight -> drain -> immediately save again!
	app.openEditExternalMCPForm(diskAfterAdd[0])
	app.extMCP.draftURL = "https://url-c.example.com/mcp"
	app.triggerSaveExternalMCPForm()
	if !app.extMCP.busy {
		t.Fatalf("expected busy=true during Edit save #1")
	}
	app.extMCP.draftURL = "https://url-d.example.com/mcp"
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if !app.extMCP.formOpen || app.extMCP.draftURL != "https://url-d.example.com/mcp" || app.extMCP.editingRev != 3 || app.extMCP.formError != "" {
		t.Fatalf("G3 violation: Edit mid-flight edit must stay open and re-bind rev=3: open=%v url=%q rev=%d err=%q",
			app.extMCP.formOpen, app.extMCP.draftURL, app.extMCP.editingRev, app.extMCP.formError)
	}
	app.triggerSaveExternalMCPForm()
	if !app.extMCP.busy {
		t.Fatalf("G3 violation: second save on re-bound Edit draft failed pre-validation: formErr=%q", app.extMCP.formError)
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy })
	if app.extMCP.formOpen || app.extMCP.formError != "" {
		t.Fatalf("expected second edit save to close cleanly, open=%v formErr=%q", app.extMCP.formOpen, app.extMCP.formError)
	}
	diskAfterEdit := config.Load(cfgPath).AI.ManagedMCPServers
	if len(diskAfterEdit) != 1 || diskAfterEdit[0].URL != "https://url-d.example.com/mcp" || diskAfterEdit[0].ManagedRev != 4 {
		t.Fatalf("G3 violation: expected single srv-g3 at url-d rev=4 on disk, got %+v", diskAfterEdit)
	}

	// 3. Stale Edit and Delete callbacks arriving after workspace switch MUST NOT wipe an
	//    unrelated preview open in the new workspace!
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "srv-unrelated"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://unrelated.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save srv-unrelated: %v", err)
	}
	srvG3 := app.findManagedMCPByName("srv-g3")
	srvUnrel := app.findManagedMCPByName("srv-unrelated")
	writeTestFile(t, filepath.Join(homeDir, ".claude.json"), `{"mcpServers":{}}`)

	// Start async Edit on srv-g3; wait until disk reflects rev 5 (goroutine finished & posted
	// its callback into uiCallbacks), then switch to rootB, build a preview for srv-unrelated,
	// and drain the delayed edit callback!
	app.openEditExternalMCPForm(*srvG3)
	app.extMCP.draftURL = "https://url-e-stale-cb.example.com/mcp"
	app.triggerSaveExternalMCPForm()
	waitForDisk := func(cond func([]mcpconfig.ManagedServer) bool, label string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond(config.Load(cfgPath).AI.ManagedMCPServers) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for disk condition: %s", label)
	}
	waitForDisk(func(list []mcpconfig.ManagedServer) bool {
		for _, s := range list {
			if s.ID == srvG3.ID && s.URL == "https://url-e-stale-cb.example.com/mcp" {
				return true
			}
		}
		return false
	}, "srv-g3 async edit persisted to disk")

	app.switchWorkspace(rootB)
	claudeMetaB, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootB)
	app.toggleExternalMCPMatrixCell(*srvUnrel, claudeMetaB)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build rootB preview for srv-unrelated: %v", err)
	}
	planB := app.extMCP.frozenPlan
	if planB == nil || !app.extMCP.previewOpen {
		t.Fatal("expected rootB preview open before delayed edit callback")
	}
	drainPostUICallbacks(t, uiCallbacks, func() bool {
		cur := app.findManagedMCPByName("srv-g3")
		return cur != nil && cur.URL == "https://url-e-stale-cb.example.com/mcp"
	})
	if app.extMCP.frozenPlan == nil || app.extMCP.frozenPlan.PlanID != planB.PlanID || !app.extMCP.previewOpen {
		t.Fatalf("G3 violation: delayed edit callback from rootA wiped unrelated preview in rootB!")
	}

	// Now start async Delete on srv-g3; wait for disk delete, switch back to rootA,
	// build preview for srv-unrelated, and drain the delayed delete callback!
	app.triggerDeleteManagedMCPServer(srvG3.ID)
	waitForDisk(func(list []mcpconfig.ManagedServer) bool {
		for _, s := range list {
			if s.ID == srvG3.ID {
				return false
			}
		}
		return true
	}, "srv-g3 async delete persisted to disk")

	app.switchWorkspace(rootA)
	claudeMetaA, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
	if len(app.extMCP.stagedOps) == 0 {
		app.toggleExternalMCPMatrixCell(*srvUnrel, claudeMetaA)
	}
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("build rootA preview for srv-unrelated: %v", err)
	}
	planA := app.extMCP.frozenPlan
	drainPostUICallbacks(t, uiCallbacks, func() bool {
		return app.findManagedMCPByName("srv-g3") == nil
	})
	if app.extMCP.frozenPlan == nil || app.extMCP.frozenPlan.PlanID != planA.PlanID || !app.extMCP.previewOpen {
		t.Fatalf("G3 violation: delayed delete callback from rootB wiped unrelated preview in rootA!")
	}
	// D2: Verify the preserved unrelated preview for srv-unrelated actually applies cleanly!
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("D2 violation: preserved unrelated preview failed to apply after unrelated delete callback: %v", err)
	}
	if app.findManagedMCPByName("srv-g3") != nil {
		t.Fatalf("expected srv-g3 deleted in catalog")
	}
}

// TestSettingsExternalMCPH1FastBounceRollbackAndRetryNeverMixBatchIDs verifies H1:
//   - After fast bounce A1 -> start A2 -> B -> A (restoring A1), launching A1 Rollback or Retry
//     and delivering A2 FIRST then A1 Rollback/Retry SECOND MUST keep (lastBatch, lastBatchPlan,
//     lastRollback, retryReviewPlan) strictly bound to the SAME BatchID (never mixing A1 & A2!).
func TestSettingsExternalMCPH1FastBounceRollbackAndRetryNeverMixBatchIDs(t *testing.T) {
	t.Parallel()
	waitFileContains := func(t *testing.T, path, substr string, want bool) {
		t.Helper()
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			raw, _ := os.ReadFile(path)
			if strings.Contains(string(raw), substr) == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		raw, _ := os.ReadFile(path)
		t.Fatalf("timed out waiting for %s contains(%q)==%v, got:\n%s", path, substr, want, string(raw))
	}
	drainQueuedNow := func(ch chan func()) {
		time.Sleep(30 * time.Millisecond)
		for {
			select {
			case fn := <-ch:
				fn()
			default:
				return
			}
		}
	}

	t.Run("rollback_A1_vs_apply_A2_never_attaches_A1_rollback_to_A2", func(t *testing.T) {
		app, homeDir, rootA, _ := newExternalMCPTestApp(t)
		rootB := t.TempDir()

		uiCallbacks := make(chan func(), 64)
		app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
		t.Cleanup(func() {
			app.winClosed.Store(true)
			app.testPostUIHook = nil
		})

		projAMCP := filepath.Join(rootA, ".mcp.json")
		claudePath := filepath.Join(homeDir, ".claude.json")
		writeTestFile(t, projAMCP, `{"mcpServers":{}}`)
		writeTestFile(t, claudePath, `{"mcpServers":{}}`)

		for _, s := range []struct{ name, url string }{
			{"h1-a1", "https://h1-a1.example.com/mcp"},
			{"h1-a2", "https://h1-a2.example.com/mcp"},
		} {
			app.openNewExternalMCPForm()
			app.extMCP.draftName = s.name
			app.extMCP.draftTransport = mcpconfig.TransportHTTP
			app.extMCP.draftURL = s.url
			if err := app.saveExternalMCPForm(); err != nil {
				t.Fatalf("save %s: %v", s.name, err)
			}
		}
		srvA1 := app.cfg.AI.ManagedMCPServers[0]
		srvA2 := app.cfg.AI.ManagedMCPServers[1]
		claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
		projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

		// 1. Complete Batch A1 writing file 甲 (~/.claude.json).
		app.toggleExternalMCPMatrixCell(srvA1, claudeMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A1: %v", err)
		}
		if err := app.applyExternalMCPPreview(); err != nil {
			t.Fatalf("apply A1: %v", err)
		}
		batchA1ID := app.extMCP.lastBatch.BatchID
		drainQueuedNow(uiCallbacks)

		// 2. Launch async Batch A2 writing file 乙 (rootA/.mcp.json), capture cbA2 without running!
		app.toggleExternalMCPMatrixCell(srvA2, projAMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A2: %v", err)
		}
		planA2ID := app.extMCP.frozenPlan.PlanID
		app.triggerApplyExternalMCPPreview()
		waitFileContains(t, projAMCP, "h1-a2", true)
		var cbA2 func()
		select {
		case cbA2 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A2 callback")
		}

		// 3. Bounce rootA -> rootB -> rootA (restores A1, clears busy) and drain switch callbacks.
		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA1ID {
			t.Fatalf("expected A1 restored after bounce, got %+v", app.extMCP.lastBatch)
		}

		// 4. Launch async Rollback of A1, capture cbRB1 without running!
		app.triggerRollbackLastExternalMCPBatch()
		waitFileContains(t, claudePath, "h1-a1", false)
		var cbRB1 func()
		select {
		case cbRB1 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A1 rollback callback")
		}

		// 5. Deliver A2 FIRST (syncs visible batch to A2), THEN deliver A1 Rollback SECOND!
		cbA2()
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID == batchA1ID {
			t.Fatalf("expected A2 active after cbA2, got %+v", app.extMCP.lastBatch)
		}
		batchA2ID := app.extMCP.lastBatch.BatchID
		cbRB1()

		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA2ID {
			t.Fatalf("H1 violation: A1 rollback corrupted visible lastBatch (want %q): %+v", batchA2ID, app.extMCP.lastBatch)
		}
		if app.extMCP.lastBatchPlan == nil || app.extMCP.lastBatchPlan.PlanID != planA2ID {
			t.Fatalf("H1 violation: lastBatchPlan mismatched visible batch A2: %+v", app.extMCP.lastBatchPlan)
		}
		if app.extMCP.lastRollback != nil {
			t.Fatalf("H1 violation: A1 rollback report attached onto visible batch A2: %+v", app.extMCP.lastRollback)
		}
		// Bounce again -> archive must STILL keep (A2, planA2, lastRollback=nil) coherent!
		drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering })
		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA2ID ||
			app.extMCP.lastBatchPlan == nil || app.extMCP.lastBatchPlan.PlanID != planA2ID ||
			app.extMCP.lastRollback != nil {
			t.Fatalf("H1 violation: archive lost coherence after bounce: batch=%+v plan=%+v rb=%+v",
				app.extMCP.lastBatch, app.extMCP.lastBatchPlan, app.extMCP.lastRollback)
		}
	})

	t.Run("retry_A1_vs_apply_A2_never_mixes_plan_or_review_card", func(t *testing.T) {
		app, homeDir, rootA, _ := newExternalMCPTestApp(t)
		rootB := t.TempDir()

		uiCallbacks := make(chan func(), 64)
		app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
		t.Cleanup(func() {
			app.winClosed.Store(true)
			app.testPostUIHook = nil
		})

		claudePath := filepath.Join(homeDir, ".claude.json")
		codexPath := filepath.Join(homeDir, ".codex", "config.toml")
		projAMCP := filepath.Join(rootA, ".mcp.json")
		writeTestFile(t, claudePath, `{"mcpServers":{}}`)
		writeTestFile(t, codexPath, "[mcp_servers.keep]\nurl = \"https://keep.example.com/mcp\"\n")
		writeTestFile(t, projAMCP, `{"mcpServers":{}}`)

		for _, s := range []struct{ name, url string }{
			{"h1-r1", "https://h1-r1.example.com/mcp"},
			{"h1-r2", "https://h1-r2.example.com/mcp"},
		} {
			app.openNewExternalMCPForm()
			app.extMCP.draftName = s.name
			app.extMCP.draftTransport = mcpconfig.TransportHTTP
			app.extMCP.draftURL = s.url
			if err := app.saveExternalMCPForm(); err != nil {
				t.Fatalf("save %s: %v", s.name, err)
			}
		}
		srvR1 := app.cfg.AI.ManagedMCPServers[0]
		srvR2 := app.cfg.AI.ManagedMCPServers[1]
		claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
		codexMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCodexUser, homeDir, rootA)
		projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

		// 1. Create partial-failure Batch A1 (Claude succeeds, Codex fails optimistic lock).
		app.toggleExternalMCPMatrixCell(srvR1, claudeMeta)
		app.toggleExternalMCPMatrixCell(srvR1, codexMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A1: %v", err)
		}
		writeTestFile(t, codexPath, "[mcp_servers.keep]\nurl = \"https://keep.example.com/mcp\"\n# external\n")
		if err := app.applyExternalMCPPreview(); err == nil {
			t.Fatalf("expected partial failure on codexPath")
		}
		batchA1ID := app.extMCP.lastBatch.BatchID
		drainQueuedNow(uiCallbacks)

		// 2. Launch async Batch A2 targeting projAMCP, capture cbA2!
		app.invalidateExternalMCPStagedFor("")
		app.toggleExternalMCPMatrixCell(srvR2, projAMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A2: %v", err)
		}
		planA2ID := app.extMCP.frozenPlan.PlanID
		app.triggerApplyExternalMCPPreview()
		waitFileContains(t, projAMCP, "h1-r2", true)
		var cbA2 func()
		select {
		case cbA2 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A2 callback")
		}

		// 3. Bounce A -> B -> A (restores partial-failure A1), drain switch callbacks, then launch Retry of A1!
		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA1ID {
			t.Fatalf("expected A1 restored after bounce")
		}
		app.triggerRetryFailedExternalMCPBatch()
		waitFileContains(t, codexPath, "h1-r1", true)
		var cbRetry1 func()
		select {
		case cbRetry1 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A1 retry callback")
		}

		// 4. Deliver A2 FIRST, then A1 Retry SECOND -> A2 + planA2 MUST remain intact and unmixed!
		cbA2()
		batchA2ID := app.extMCP.lastBatch.BatchID
		cbRetry1()
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA2ID ||
			app.extMCP.lastBatchPlan == nil || app.extMCP.lastBatchPlan.PlanID != planA2ID ||
			app.extMCP.retryReviewPlan != nil {
			t.Fatalf("H1 violation: A1 retry mixed with visible A2: batch=%+v plan=%+v review=%+v",
				app.extMCP.lastBatch, app.extMCP.lastBatchPlan, app.extMCP.retryReviewPlan)
		}
		drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering })
	})

	// I1: Reverse delivery order (A1 Rollback FIRST, then A2 SECOND) MUST still expose
	// A2 as visible & rollbackable while retaining A1's rollback report under batchesByID!
	t.Run("reverse_order_A1_rollback_then_A2_preserves_A2_rollback_entry", func(t *testing.T) {
		app, homeDir, rootA, _ := newExternalMCPTestApp(t)
		rootB := t.TempDir()

		uiCallbacks := make(chan func(), 64)
		app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
		t.Cleanup(func() {
			app.winClosed.Store(true)
			app.testPostUIHook = nil
		})

		projAMCP := filepath.Join(rootA, ".mcp.json")
		claudePath := filepath.Join(homeDir, ".claude.json")
		writeTestFile(t, projAMCP, `{"mcpServers":{}}`)
		writeTestFile(t, claudePath, `{"mcpServers":{}}`)

		for _, s := range []struct{ name, url string }{
			{"i1-a1", "https://i1-a1.example.com/mcp"},
			{"i1-a2", "https://i1-a2.example.com/mcp"},
		} {
			app.openNewExternalMCPForm()
			app.extMCP.draftName = s.name
			app.extMCP.draftTransport = mcpconfig.TransportHTTP
			app.extMCP.draftURL = s.url
			if err := app.saveExternalMCPForm(); err != nil {
				t.Fatalf("save %s: %v", s.name, err)
			}
		}
		srvA1 := app.cfg.AI.ManagedMCPServers[0]
		srvA2 := app.cfg.AI.ManagedMCPServers[1]
		claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
		projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

		app.toggleExternalMCPMatrixCell(srvA1, claudeMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A1: %v", err)
		}
		if err := app.applyExternalMCPPreview(); err != nil {
			t.Fatalf("apply A1: %v", err)
		}
		batchA1ID := app.extMCP.lastBatch.BatchID
		drainQueuedNow(uiCallbacks)

		app.toggleExternalMCPMatrixCell(srvA2, projAMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A2: %v", err)
		}
		planA2ID := app.extMCP.frozenPlan.PlanID
		app.triggerApplyExternalMCPPreview()
		waitFileContains(t, projAMCP, "i1-a2", true)
		var cbA2 func()
		select {
		case cbA2 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A2 callback")
		}

		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		app.triggerRollbackLastExternalMCPBatch()
		waitFileContains(t, claudePath, "i1-a1", false)
		var cbRB1 func()
		select {
		case cbRB1 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A1 rollback callback")
		}

		// Reverse order: deliver A1 Rollback FIRST, THEN deliver A2 SECOND!
		cbRB1()
		cbA2()
		drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering })

		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID == batchA1ID ||
			app.extMCP.lastBatchPlan == nil || app.extMCP.lastBatchPlan.PlanID != planA2ID ||
			app.extMCP.lastRollback != nil {
			t.Fatalf("I1 violation: reverse delivery stranded A2 without visible rollback entry: batch=%+v plan=%+v rb=%+v",
				app.extMCP.lastBatch, app.extMCP.lastBatchPlan, app.extMCP.lastRollback)
		}
		batchA2ID := app.extMCP.lastBatch.BatchID
		if archivedA1 := app.extMCP.batchesByID[batchA1ID]; archivedA1 == nil || archivedA1.lastRollback == nil {
			t.Fatalf("expected A1 rollback report preserved independently under batchesByID[%q]: %+v", batchA1ID, archivedA1)
		}

		// Bounce rootA -> rootB -> rootA -> STILL restores A2 and rolls back A2 cleanly!
		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA2ID {
			t.Fatalf("I1 violation: bounce after reverse delivery lost A2 (%q): %+v", batchA2ID, app.extMCP.lastBatch)
		}
		rep, err := app.rollbackLastExternalMCPBatch()
		if err != nil || rep == nil || len(rep.Files) != 1 || rep.Files[0].Status != mcpconfig.RollbackRestored {
			t.Fatalf("I1 violation: A2 rollback failed: rep=%+v err=%v", rep, err)
		}
		if raw, _ := os.ReadFile(projAMCP); strings.Contains(string(raw), "i1-a2") {
			t.Fatalf("I1 violation: A2 rollback did not remove i1-a2 from projAMCP:\n%s", string(raw))
		}
	})

	// I1: Reverse delivery order for Retry (A1 Retry FIRST, then A2 SECOND) also preserves A2!
	t.Run("reverse_order_A1_retry_then_A2_preserves_A2_rollback_entry", func(t *testing.T) {
		app, homeDir, rootA, _ := newExternalMCPTestApp(t)
		rootB := t.TempDir()

		uiCallbacks := make(chan func(), 64)
		app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
		t.Cleanup(func() {
			app.winClosed.Store(true)
			app.testPostUIHook = nil
		})

		claudePath := filepath.Join(homeDir, ".claude.json")
		codexPath := filepath.Join(homeDir, ".codex", "config.toml")
		projAMCP := filepath.Join(rootA, ".mcp.json")
		writeTestFile(t, claudePath, `{"mcpServers":{}}`)
		writeTestFile(t, codexPath, "[mcp_servers.keep]\nurl = \"https://keep.example.com/mcp\"\n")
		writeTestFile(t, projAMCP, `{"mcpServers":{}}`)

		for _, s := range []struct{ name, url string }{
			{"i1-r1", "https://i1-r1.example.com/mcp"},
			{"i1-r2", "https://i1-r2.example.com/mcp"},
		} {
			app.openNewExternalMCPForm()
			app.extMCP.draftName = s.name
			app.extMCP.draftTransport = mcpconfig.TransportHTTP
			app.extMCP.draftURL = s.url
			if err := app.saveExternalMCPForm(); err != nil {
				t.Fatalf("save %s: %v", s.name, err)
			}
		}
		srvR1 := app.cfg.AI.ManagedMCPServers[0]
		srvR2 := app.cfg.AI.ManagedMCPServers[1]
		claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
		codexMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCodexUser, homeDir, rootA)
		projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

		app.toggleExternalMCPMatrixCell(srvR1, claudeMeta)
		app.toggleExternalMCPMatrixCell(srvR1, codexMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A1: %v", err)
		}
		writeTestFile(t, codexPath, "[mcp_servers.keep]\nurl = \"https://keep.example.com/mcp\"\n# external\n")
		if err := app.applyExternalMCPPreview(); err == nil {
			t.Fatalf("expected partial failure on codexPath")
		}
		batchA1ID := app.extMCP.lastBatch.BatchID
		drainQueuedNow(uiCallbacks)

		app.invalidateExternalMCPStagedFor("")
		app.toggleExternalMCPMatrixCell(srvR2, projAMeta)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("preview A2: %v", err)
		}
		planA2ID := app.extMCP.frozenPlan.PlanID
		app.triggerApplyExternalMCPPreview()
		waitFileContains(t, projAMCP, "i1-r2", true)
		var cbA2 func()
		select {
		case cbA2 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A2 callback")
		}

		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		app.triggerRetryFailedExternalMCPBatch()
		waitFileContains(t, codexPath, "i1-r1", true)
		var cbRetry1 func()
		select {
		case cbRetry1 = <-uiCallbacks:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for A1 retry callback")
		}

		// Reverse order: A1 Retry FIRST, A2 SECOND!
		cbRetry1()
		cbA2()
		drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering })

		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID == batchA1ID ||
			app.extMCP.lastBatchPlan == nil || app.extMCP.lastBatchPlan.PlanID != planA2ID {
			t.Fatalf("I1 violation: reverse retry delivery stranded A2: batch=%+v plan=%+v",
				app.extMCP.lastBatch, app.extMCP.lastBatchPlan)
		}
		batchA2ID := app.extMCP.lastBatch.BatchID
		if archivedA1 := app.extMCP.batchesByID[batchA1ID]; archivedA1 == nil || len(archivedA1.lastBatch.Attempts) != 2 {
			t.Fatalf("expected A1 retried batch (2 attempts) preserved under batchesByID[%q]: %+v", batchA1ID, archivedA1)
		}
		app.switchWorkspace(rootB)
		app.switchWorkspace(rootA)
		drainQueuedNow(uiCallbacks)
		if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA2ID {
			t.Fatalf("I1 violation: bounce lost A2 after reverse retry delivery")
		}
		if _, err := app.rollbackLastExternalMCPBatch(); err != nil {
			t.Fatalf("I1 violation: A2 rollback failed: %v", err)
		}
		if raw, _ := os.ReadFile(projAMCP); strings.Contains(string(raw), "i1-r2") {
			t.Fatalf("I1 violation: A2 rollback did not undo i1-r2:\n%s", string(raw))
		}
	})
}

// TestSettingsExternalMCPI2SameRootFastBouncePreWriteNotifiesRebuiltManager verifies I2:
// Using a deterministic pre-write sync point, rootA launches an apply, bounces A -> B -> A
// BEFORE the disk write executes, rebuilds a.ai.mgr on A with old snapshots + active AuthOps,
// and THEN releases the disk write. Both project and user nodes in the rebuilt Manager MUST
// be invalidated (AuthOp cleared, Tools cleared, ConfigRev bumped) and discovery/matrix synced!
func TestSettingsExternalMCPI2SameRootFastBouncePreWriteNotifiesRebuiltManager(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude binary")
	}
	app, homeDir, rootA, _ := newExternalMCPTestApp(t)
	rootB := t.TempDir()
	t.Setenv("HOME", homeDir)

	uiCallbacks := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	claudePath := filepath.Join(homeDir, ".claude.json")
	projAMCP := filepath.Join(rootA, ".mcp.json")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "i2-user": { "type": "http", "url": "https://i2-user-v1.example.com/mcp" }
  }
}`)
	writeTestFile(t, projAMCP, `{
  "mcpServers": {
    "i2-proj": { "type": "http", "url": "https://i2-proj-v1.example.com/mcp" }
  }
}`)
	app.refreshExternalMCPDiscovery()

	for _, s := range []struct{ name, url string }{
		{"i2-user", "https://i2-user-v2.example.com/mcp"},
		{"i2-proj", "https://i2-proj-v2.example.com/mcp"},
	} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = s.name
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = s.url
		if err := app.saveExternalMCPForm(); err != nil {
			t.Fatalf("save %s: %v", s.name, err)
		}
	}
	srvUser := app.findManagedMCPByName("i2-user")
	srvProj := app.findManagedMCPByName("i2-proj")
	claudeMetaA, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)
	projMetaA, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)

	app.toggleExternalMCPMatrixCell(*srvUser, claudeMetaA)
	app.toggleExternalMCPMatrixCell(*srvProj, projMetaA)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview: %v", err)
	}
	for _, r := range append([]mcpconfig.PreviewRow(nil), app.extMCP.frozenPlan.Rows...) {
		app.setPreviewRowConflictDecision(r, "overwrite")
		drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy && app.extMCP.frozenPlan != nil })
	}

	// Deterministic pre-write sync point: pause executeFrozenApplyWork BEFORE writing disk!
	beforeEntered := make(chan struct{})
	beforeRelease := make(chan struct{})
	app.extMCP.testBeforeDiskWriteHook = func() {
		close(beforeEntered)
		<-beforeRelease
	}
	app.triggerApplyExternalMCPPreview()
	app.extMCP.testBeforeDiskWriteHook = nil
	<-beforeEntered

	// While disk write is STILL blocked, bounce A -> B -> A and rebuild a.ai.mgr on A
	// establishing old v1 snapshots & active AuthOps on BOTH i2-proj and i2-user!
	app.switchWorkspace(rootB)
	app.switchWorkspace(rootA)

	fakeBin := filepath.Join(t.TempDir(), "fake-claude-i2")
	writeTestFile(t, fakeBin, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(fakeBin, 0o755)
	rebuiltMgrA := ai.NewManager(app.eng, ai.NewSessionStore(t.TempDir()), nil)
	t.Cleanup(rebuiltMgrA.Close)
	cbA := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
	rebuiltMgrA.RegisterBackend(cbA)
	app.ai.mgr = rebuiltMgrA

	sessA := &ai.Session{ID: "i2-rebuilt-a", WorkspaceRoot: rootA, BackendID: cbA.ID(), BackendKind: ai.BackendClaudeCLI}
	rebuiltMgrA.PutSession(sessA)
	if _, err := rebuiltMgrA.RefreshMCPStatus(context.Background(), sessA.ID); err != nil {
		t.Fatalf("rebuiltMgrA initial RefreshMCPStatus: %v", err)
	}
	rebuiltMgrA.RecordMCPAuthIncident(sessA.ID, "i2-user", ai.MCPErrorOAuthExpired, "exp", nil)
	rebuiltMgrA.RecordMCPAuthIncident(sessA.ID, "i2-proj", ai.MCPErrorOAuthExpired, "exp", nil)
	userBind, _, _, err := rebuiltMgrA.BeginMCPAuth(sessA.ID, "i2-user", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth i2-user: %v", err)
	}
	projBind, _, _, err := rebuiltMgrA.BeginMCPAuth(sessA.ID, "i2-proj", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth i2-proj: %v", err)
	}

	// Release disk write -> executes on disk -> posts UI callback -> notifies rebuiltMgrA!
	close(beforeRelease)
	drainPostUICallbacks(t, uiCallbacks, func() bool {
		return app.extMCP.lastBatch != nil && app.extMCP.discoveryLoaded && !app.extMCP.discovering
	})

	snap := rebuiltMgrA.MCPSnapshot(sessA.ID)
	var gotUser, gotProj ai.MCPServerStatus
	for _, s := range snap.Servers {
		switch s.Name {
		case "i2-user":
			gotUser = s
		case "i2-proj":
			gotProj = s
		}
	}
	if gotProj.AuthOp != nil || gotProj.ConfigRev == projBind.ConfigRev || len(gotProj.Tools) != 0 || gotProj.Status != ai.MCPStatusNeedsReload {
		t.Fatalf("I2 violation: rebuilt Manager on same rootA missed project node invalidation: %+v", gotProj)
	}
	if gotUser.AuthOp != nil || gotUser.ConfigRev == userBind.ConfigRev || len(gotUser.Tools) != 0 || gotUser.Status != ai.MCPStatusNeedsReload {
		t.Fatalf("I2 violation: rebuilt Manager on same rootA missed user node invalidation: %+v", gotUser)
	}
	if st, _ := app.externalMCPTargetCellState(*srvProj, projMetaA); st != extCellSynced {
		t.Fatalf("I2 violation: rootA matrix cell for i2-proj did not sync: %v", st)
	}
	if st, _ := app.externalMCPTargetCellState(*srvUser, claudeMetaA); st != extCellSynced {
		t.Fatalf("I2 violation: rootA matrix cell for i2-user did not sync: %v", st)
	}
}

// TestSettingsExternalMCPI5RemovePreviewRejectsChangedManagedRevAndAllowsUnrelated verifies I5:
//   - Project A runs a delayed reverse pull on managed server X (bumping X rev 1 -> 2 on disk).
//   - Before A's pull callback drains, user switches to Project B and builds an explicit remove
//     preview using X (still at rev 1 in memory) for another physical target (~/.claude.json).
//   - After A's pull callback drains (advancing X to rev 2 in memory), applying the stale remove
//     preview for X MUST be blocked and keep ~/.claude.json untouched!
//   - Conversely, a remove preview referencing an UNRELATED server U (rev 1 unchanged) MUST succeed!
func TestSettingsExternalMCPI5RemovePreviewRejectsChangedManagedRevAndAllowsUnrelated(t *testing.T) {
	t.Parallel()
	setupAndPullX := func(t *testing.T) (*App, string, string, string, chan func(), mcpconfig.ManagedServer, mcpconfig.ManagedServer) {
		t.Helper()
		app, homeDir, rootA, cfgPath := newExternalMCPTestApp(t)
		rootB := t.TempDir()
		uiCallbacks := make(chan func(), 64)
		app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
		t.Cleanup(func() {
			app.winClosed.Store(true)
			app.testPostUIHook = nil
		})

		claudePath := filepath.Join(homeDir, ".claude.json")
		cursorPath := filepath.Join(homeDir, ".cursor", "mcp.json")
		projAMCP := filepath.Join(rootA, ".mcp.json")
		writeTestFile(t, claudePath, `{"mcpServers":{"srv-x":{"type":"http","url":"https://x-v1.example.com/mcp"}}}`)
		writeTestFile(t, cursorPath, `{"mcpServers":{"srv-u":{"url":"https://u-v1.example.com/mcp"}}}`)
		writeTestFile(t, projAMCP, `{"mcpServers":{"srv-x":{"type":"http","url":"https://x-pulled-v2.example.com/mcp"}}}`)

		for _, s := range []struct{ name, url string }{
			{"srv-x", "https://x-v1.example.com/mcp"},
			{"srv-u", "https://u-v1.example.com/mcp"},
		} {
			app.openNewExternalMCPForm()
			app.extMCP.draftName = s.name
			app.extMCP.draftTransport = mcpconfig.TransportHTTP
			app.extMCP.draftURL = s.url
			if err := app.saveExternalMCPForm(); err != nil {
				t.Fatalf("save %s: %v", s.name, err)
			}
		}
		srvX := *app.findManagedMCPByName("srv-x")
		srvU := *app.findManagedMCPByName("srv-u")

		// On rootA, stage ActionPull for srv-x from rootA/.mcp.json and start async apply!
		app.refreshExternalMCPDiscovery()
		projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)
		app.extMCP.stagedOps = []mcpconfig.StagedOp{{
			ID:         "op-pull-x-a",
			Action:     mcpconfig.ActionPull,
			ManagedID:  srvX.ID,
			ManagedRev: srvX.ManagedRev,
			TargetID:   projAMeta.ID,
			FilePath:   projAMCP,
			RawName:    srvX.Name,
		}}
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("build pull preview: %v", err)
		}
		app.triggerApplyExternalMCPPreview()

		// Wait until pull commits srv-x rev=2 on disk (callback still queued in uiCallbacks!).
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			if list := config.Load(cfgPath).AI.ManagedMCPServers; len(list) > 0 && list[0].ManagedRev == 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return app, homeDir, rootA, rootB, uiCallbacks, srvX, srvU
	}

	t.Run("remove_preview_for_same_managed_X_blocked_after_delayed_pull", func(t *testing.T) {
		app, homeDir, _, rootB, uiCallbacks, srvX, _ := setupAndPullX(t)
		claudePath := filepath.Join(homeDir, ".claude.json")

		// Switch to rootB BEFORE pull callback drains -> srvX is still rev 1 in memory!
		app.switchWorkspace(rootB)
		app.refreshExternalMCPDiscovery()
		claudeMetaB, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootB)
		_, physX := app.externalMCPTargetCellState(srvX, claudeMetaB)
		if physX == nil {
			t.Fatal("expected discovered srv-x in ~/.claude.json")
		}
		app.stageExternalMCPRemove(srvX, claudeMetaB, physX)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("build remove preview for srv-x: %v", err)
		}

		// Now drain A's pull callback -> srv-x advances to rev 2 in memory!
		drainPostUICallbacks(t, uiCallbacks, func() bool {
			cur := app.findManagedMCPByName("srv-x")
			return cur != nil && cur.ManagedRev == 2
		})

		// Applying stale remove preview bound to srv-x rev 1 MUST be rejected!
		if err := app.applyExternalMCPPreview(); err == nil {
			t.Fatalf("I5 violation: stale remove preview for changed ManagedID srv-x (rev 1 vs 2) was allowed to execute")
		}
		if raw, _ := os.ReadFile(claudePath); !strings.Contains(string(raw), "srv-x") {
			t.Fatalf("I5 violation: ~/.claude.json lost srv-x despite stale ManagedRev:\n%s", string(raw))
		}
	})

	t.Run("remove_preview_for_unrelated_managed_U_still_succeeds_after_delayed_pull_on_X", func(t *testing.T) {
		app, homeDir, _, rootB, uiCallbacks, _, srvU := setupAndPullX(t)
		cursorPath := filepath.Join(homeDir, ".cursor", "mcp.json")

		app.switchWorkspace(rootB)
		app.refreshExternalMCPDiscovery()
		cursorMetaB, _ := mcpconfig.LookupTarget(mcpconfig.TargetCursorUser, homeDir, rootB)
		_, physU := app.externalMCPTargetCellState(srvU, cursorMetaB)
		if physU == nil {
			t.Fatal("expected discovered srv-u in ~/.cursor/mcp.json")
		}
		app.stageExternalMCPRemove(srvU, cursorMetaB, physU)
		if err := app.buildExternalMCPPreview(); err != nil {
			t.Fatalf("build remove preview for srv-u: %v", err)
		}

		// Drain A's pull callback -> srv-x advances to rev 2 while srv-u stays rev 1!
		drainPostUICallbacks(t, uiCallbacks, func() bool {
			cur := app.findManagedMCPByName("srv-x")
			return cur != nil && cur.ManagedRev == 2
		})

		// Remove preview referencing UNRELATED srv-u (rev 1 unchanged) MUST succeed cleanly!
		if err := app.applyExternalMCPPreview(); err != nil {
			t.Fatalf("I5 violation: remove preview for unrelated srv-u failed after pull on srv-x: %v", err)
		}
		if raw, _ := os.ReadFile(cursorPath); strings.Contains(string(raw), "srv-u") {
			t.Fatalf("expected srv-u removed from ~/.cursor/mcp.json, got:\n%s", string(raw))
		}
	})
}

// TestSettingsExternalMCPH2CrossRootSharedUserApplyUpdatesNewManagerAndDiscovery verifies H2:
//   - When rootA launches a shared user-level apply, switches to rootB (rebuilding a.ai.mgr
//     and scanning rootB) before completion, delivering the callback notifies the NEW Manager
//     on rootB for unshadowed user servers (preserving rootB's project-overridden servers)
//     and refreshes rootB's discovery while keeping rootB's batch history isolated.
//   - Pure project-scoped (.mcp.json) changes on rootA leave rootB completely untouched.
func TestSettingsExternalMCPH2CrossRootSharedUserApplyUpdatesNewManagerAndDiscovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude binary")
	}
	app, homeDir, rootA, _ := newExternalMCPTestApp(t)
	rootB := t.TempDir()
	t.Setenv("HOME", homeDir)

	uiCallbacks := make(chan func(), 64)
	app.testPostUIHook = func(fn func()) { uiCallbacks <- fn }
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})

	claudePath := filepath.Join(homeDir, ".claude.json")
	projBMCP := filepath.Join(rootB, ".mcp.json")
	projAMCP := filepath.Join(rootA, ".mcp.json")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "shared-u": { "type": "http", "url": "https://user-v1.example.com/mcp" },
    "shadowed-u": { "type": "http", "url": "https://shadow-v1.example.com/mcp" }
  }
}`)
	writeTestFile(t, projBMCP, `{
  "mcpServers": {
    "shadowed-u": { "type": "http", "url": "https://proj-b-override.example.com/mcp" }
  }
}`)
	writeTestFile(t, projAMCP, `{"mcpServers":{}}`)

	app.refreshExternalMCPDiscovery()
	for _, s := range []struct{ name, url string }{
		{"shared-u", "https://user-v2.example.com/mcp"},
		{"shadowed-u", "https://shadow-v2.example.com/mcp"},
		{"proj-a-only", "https://proj-a-only.example.com/mcp"},
	} {
		app.openNewExternalMCPForm()
		app.extMCP.draftName = s.name
		app.extMCP.draftTransport = mcpconfig.TransportHTTP
		app.extMCP.draftURL = s.url
		if err := app.saveExternalMCPForm(); err != nil {
			t.Fatalf("save %s: %v", s.name, err)
		}
	}
	srvShared := app.findManagedMCPByName("shared-u")
	srvShadow := app.findManagedMCPByName("shadowed-u")
	srvProjOnly := app.findManagedMCPByName("proj-a-only")
	claudeMetaA, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootA)

	// 1. Stage shared user-level overwrites on rootA and launch async apply.
	app.toggleExternalMCPMatrixCell(*srvShared, claudeMetaA)
	app.toggleExternalMCPMatrixCell(*srvShadow, claudeMetaA)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview user overwrite: %v", err)
	}
	for _, r := range append([]mcpconfig.PreviewRow(nil), app.extMCP.frozenPlan.Rows...) {
		app.setPreviewRowConflictDecision(r, "overwrite")
		drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.busy && app.extMCP.frozenPlan != nil })
	}
	drainQueued := func() {
		for {
			select {
			case fn := <-uiCallbacks:
				fn()
			default:
				return
			}
		}
	}
	waitApplyCallback := func(filePath, wantSubstr string) func() {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case fn := <-uiCallbacks:
				if data, err := os.ReadFile(filePath); err == nil && strings.Contains(string(data), wantSubstr) {
					return fn
				}
				// Unrelated postUI callback (e.g. deps/plugin sync from switchWorkspace);
				// execute it and keep waiting for the actual apply completion callback.
				fn()
			case <-deadline:
				t.Fatalf("timed out waiting for apply callback writing %q to %s", wantSubstr, filePath)
			}
		}
	}

	drainQueued()
	app.triggerApplyExternalMCPPreview()
	cbUserApply := waitApplyCallback(claudePath, "user-v2.example.com")

	// 2. Switch to rootB and simulate a rebuilt Manager (as AI sidebar rebuilds on workspace switch)
	//    with active AuthOps on BOTH shared-u (user scope) and shadowed-u (project override)!
	app.switchWorkspace(rootB)
	fakeBin := filepath.Join(t.TempDir(), "fake-claude-h2")
	writeTestFile(t, fakeBin, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(fakeBin, 0o755)
	newMgrB := ai.NewManager(app.eng, ai.NewSessionStore(t.TempDir()), nil)
	t.Cleanup(newMgrB.Close)
	cbB := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
	newMgrB.RegisterBackend(cbB)
	app.ai.mgr = newMgrB
	sessB := &ai.Session{ID: "h2-sess-b", WorkspaceRoot: rootB, BackendID: cbB.ID(), BackendKind: ai.BackendClaudeCLI}
	newMgrB.PutSession(sessB)
	if _, err := newMgrB.RefreshMCPStatus(context.Background(), sessB.ID); err != nil {
		t.Fatalf("sessB initial refresh: %v", err)
	}
	newMgrB.RecordMCPAuthIncident(sessB.ID, "shared-u", ai.MCPErrorOAuthExpired, "exp", nil)
	newMgrB.RecordMCPAuthIncident(sessB.ID, "shadowed-u", ai.MCPErrorOAuthExpired, "exp", nil)
	sharedBindB, _, _, err := newMgrB.BeginMCPAuth(sessB.ID, "shared-u", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth shared-u: %v", err)
	}
	shadowBindB, _, _, err := newMgrB.BeginMCPAuth(sessB.ID, "shadowed-u", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth shadowed-u: %v", err)
	}

	// Simulate rootB having an older pre-v2 discovery cache before cbUserApply arrives.
	app.extMCP.discoveredNodes = []mcpconfig.DiscoveredNode{{
		TargetID:   mcpconfig.TargetClaudeUser,
		Scope:      mcpconfig.ScopeUser,
		ConfigPath: claudePath,
		RawName:    "shared-u",
		ServerSpec: mcpconfig.ServerSpec{Name: "shared-u", Transport: mcpconfig.TransportHTTP, URL: "https://user-v1.example.com/mcp"},
	}}
	app.extMCP.discoveryLoaded = true

	// 3. Deliver cbUserApply and drain the triggered rootB discovery refresh!
	cbUserApply()
	drainPostUICallbacks(t, uiCallbacks, func() bool { return !app.extMCP.discovering && app.extMCP.discoveryLoaded })

	if app.extMCP.lastBatch != nil {
		t.Fatalf("H2 violation: rootA batch leaked into rootB visible lastBatch: %+v", app.extMCP.lastBatch)
	}
	claudeMetaB, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, rootB)
	if st, _ := app.externalMCPTargetCellState(*srvShared, claudeMetaB); st != extCellSynced {
		t.Fatalf("H2 violation: rootB discovery/matrix did not reflect updated shared-u v2, got %v", st)
	}
	snapB := newMgrB.MCPSnapshot(sessB.ID)
	var gotShared, gotShadow ai.MCPServerStatus
	for _, s := range snapB.Servers {
		switch s.Name {
		case "shared-u":
			gotShared = s
		case "shadowed-u":
			gotShadow = s
		}
	}
	if gotShared.AuthOp != nil || gotShared.ConfigRev == sharedBindB.ConfigRev {
		t.Fatalf("H2 violation: rebuilt Manager on rootB missed shared-u invalidation: %+v", gotShared)
	}
	if gotShadow.AuthOp == nil || gotShadow.AuthOp.OpSeq != shadowBindB.OpSeq {
		t.Fatalf("H2 violation: rootB project-overridden shadowed-u should remain unaffected: %+v", gotShadow)
	}

	// 4. Pure project-only change on rootA MUST leave rootB's discovery and Manager untouched!
	app.switchWorkspace(rootA)
	projAMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, rootA)
	app.toggleExternalMCPMatrixCell(*srvProjOnly, projAMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview proj-a-only: %v", err)
	}
	drainQueued()
	app.triggerApplyExternalMCPPreview()
	cbProjOnly := waitApplyCallback(projAMCP, "proj-a-only.example.com")
	app.switchWorkspace(rootB)
	app.refreshExternalMCPDiscovery()
	discSeqBefore := app.extMCP.discoverSeq
	cbProjOnly()
	if app.extMCP.discoverSeq != discSeqBefore || app.extMCP.discovering {
		t.Fatalf("H2 violation: pure project change on rootA triggered unnecessary rescan on rootB")
	}
}

// TestSettingsExternalMCPH3UnrelatedWindowBroadcastStillAllowsDraftResave verifies H3:
//   - Window A creates X (ver 2) while user edits X mid-flight.
//   - Before Window A's callback runs, Window B updates UNRELATED server Y (ver 3) and its
//     broadcast lands on Window A first.
//   - Window A rejects stale catalog ver 2 (preserving Y!) yet STILL re-binds X's draft
//     (editingID/editingRev) so the user's second Save succeeds directly without losing Y!
//   - Conversely, if Window B updated X ITSELF, Window A refuses to re-bind and surfaces conflict.
func TestSettingsExternalMCPH3UnrelatedWindowBroadcastStillAllowsDraftResave(t *testing.T) {
	appA, _, _, cfgPath := newExternalMCPTestApp(t)
	engB, err := engine.New(t.TempDir(), "winB-h3")
	if err != nil {
		t.Fatalf("engine.New winB: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })
	appB := NewApp(engB, "WinB-H3", cfgPath)
	cleanupTestApp(t, appB)

	cbA := make(chan func(), 64)
	appA.setTestPostUIHook(externalMCPCallbackQueue(cbA))
	t.Cleanup(func() {
		appA.winClosed.Store(true)
		appB.winClosed.Store(true)
		appA.testPostUIHook = nil
	})

	keyA := new(mygo.Window)
	keyB := new(mygo.Window)
	winRegMu.Lock()
	if windowApps == nil {
		windowApps = map[*mygo.Window]*App{}
	}
	windowApps[keyA] = appA
	windowApps[keyB] = appB
	winRegMu.Unlock()
	t.Cleanup(func() {
		winRegMu.Lock()
		delete(windowApps, keyA)
		delete(windowApps, keyB)
		winRegMu.Unlock()
	})

	// Seed Y on disk so both windows start with Y (rev 1).
	appB.openNewExternalMCPForm()
	appB.extMCP.draftName = "srv-y"
	appB.extMCP.draftTransport = mcpconfig.TransportHTTP
	appB.extMCP.draftURL = "https://y-v1.example.com/mcp"
	if err := appB.saveExternalMCPForm(); err != nil {
		t.Fatalf("seed Y: %v", err)
	}
	drainPostUICallbacks(t, cbA, func() bool { return appA.findManagedMCPByName("srv-y") != nil })

	// 1. Window A submits new server X (x1), edits draft mid-flight to x2!
	appA.openNewExternalMCPForm()
	appA.extMCP.draftName = "srv-x"
	appA.extMCP.draftTransport = mcpconfig.TransportHTTP
	appA.extMCP.draftURL = "https://x1.example.com/mcp"
	appA.triggerSaveExternalMCPForm()
	appA.extMCP.draftURL = "https://x2.example.com/mcp"

	// Wait for X (rev 1) to land on disk, capture Window A's save callback WITHOUT running it!
	var saveXCB func()
	select {
	case saveXCB = <-cbA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Window A save X callback")
	}

	// 2. Window B edits ONLY unrelated Y (y-v2) -> pushes HIGHER catalog ver broadcast to Window A!
	srvY := appB.findManagedMCPByName("srv-y")
	appB.openEditExternalMCPForm(*srvY)
	appB.extMCP.draftURL = "https://y-v2.example.com/mcp"
	if err := appB.saveExternalMCPForm(); err != nil {
		t.Fatalf("appB edit Y: %v", err)
	}
	// Deliver Window B's newer broadcast (ver 3, containing X rev 1 + Y rev 2) to Window A FIRST!
	drainPostUICallbacks(t, cbA, func() bool {
		y := appA.findManagedMCPByName("srv-y")
		return y != nil && y.URL == "https://y-v2.example.com/mcp"
	})

	// 3. Now deliver Window A's older ver 2 saveXCB!
	saveXCB()
	if y := appA.findManagedMCPByName("srv-y"); y == nil || y.URL != "https://y-v2.example.com/mcp" {
		t.Fatalf("H3 violation: stale ver 2 save clobbered Y v2: %+v", y)
	}
	if !appA.extMCP.formOpen || appA.extMCP.draftURL != "https://x2.example.com/mcp" ||
		appA.extMCP.editingID == "" || appA.extMCP.editingRev != 1 || appA.extMCP.formError != "" {
		t.Fatalf("H3 violation: unrelated Y update blocked X draft rebind: open=%v url=%q id=%q rev=%d err=%q",
			appA.extMCP.formOpen, appA.extMCP.draftURL, appA.extMCP.editingID, appA.extMCP.editingRev, appA.extMCP.formError)
	}

	// 4. Directly save X a second time from the still-open form -> succeeds and preserves Y v2!
	appA.triggerSaveExternalMCPForm()
	if !appA.extMCP.busy {
		t.Fatalf("H3 violation: second save of X failed pre-validation: formErr=%q", appA.extMCP.formError)
	}
	drainPostUICallbacks(t, cbA, func() bool { return !appA.extMCP.busy })
	if appA.extMCP.formOpen || appA.extMCP.formError != "" {
		t.Fatalf("expected second save of X to close cleanly, open=%v err=%q", appA.extMCP.formOpen, appA.extMCP.formError)
	}
	finalDisk := config.Load(cfgPath).AI.ManagedMCPServers
	var gotX, gotY mcpconfig.ManagedServer
	for _, s := range finalDisk {
		switch s.Name {
		case "srv-x":
			gotX = s
		case "srv-y":
			gotY = s
		}
	}
	if gotX.URL != "https://x2.example.com/mcp" || gotX.ManagedRev != 2 || gotY.URL != "https://y-v2.example.com/mcp" {
		t.Fatalf("H3 violation: disk state mismatch after second save: X=%+v Y=%+v", gotX, gotY)
	}

	// 5. Negative case: Window B updates X ITSELF (rev 3) while Window A saves X (rev 2 -> 3) ->
	//    Window A MUST keep draft open and report conflict (never silently rebind)!
	appA.openEditExternalMCPForm(gotX)
	appA.extMCP.draftURL = "https://x3-a.example.com/mcp"
	appA.triggerSaveExternalMCPForm()
	appA.extMCP.draftURL = "https://x4-a-draft.example.com/mcp"
	var saveX3CB func()
	select {
	case saveX3CB = <-cbA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for saveX3CB")
	}
	// Window B updates X itself to rev 4 and broadcasts to A before saveX3CB runs!
	appB.cfg = config.Load(cfgPath)
	appB.openEditExternalMCPForm(*appB.findManagedMCPByName("srv-x"))
	appB.extMCP.draftURL = "https://x4-b-conflict.example.com/mcp"
	if err := appB.saveExternalMCPForm(); err != nil {
		t.Fatalf("appB edit X to rev 4: %v", err)
	}
	drainPostUICallbacks(t, cbA, func() bool {
		x := appA.findManagedMCPByName("srv-x")
		return x != nil && x.URL == "https://x4-b-conflict.example.com/mcp"
	})
	saveX3CB()
	if !appA.extMCP.formOpen || appA.extMCP.draftURL != "https://x4-a-draft.example.com/mcp" || appA.extMCP.formError == "" {
		t.Fatalf("H3 violation: concurrent X conflict must keep draft open & show conflict error: open=%v url=%q err=%q",
			appA.extMCP.formOpen, appA.extMCP.draftURL, appA.extMCP.formError)
	}
}

// TestSettingsExternalMCPH6RollbackExistingProjectFileTriggersUserFallbackAndRestoresMetadata verifies H6:
//   - Existing root/.mcp.json contains keep-proj and mod-x (with static header).
//   - User ~/.claude.json contains shared-x (plain HTTP) and keep-sib.
//   - Apply adds shared-x (with static header) and modifies mod-x (removes header) in root/.mcp.json.
//   - Conditional rollback (RollbackRestored, NOT RollbackDeletedNewFile!) immediately resolves
//     shared-x back to user scope (AuthMode=""), restores mod-x's project header metadata,
//     preserves keep-sib's AuthOp, and ensures subsequent user edits to shared-x are NOT shadowed!
func TestSettingsExternalMCPH6RollbackExistingProjectFileTriggersUserFallbackAndRestoresMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for fake claude binary")
	}
	app, homeDir, projRoot, _ := newExternalMCPTestApp(t)
	t.Setenv("HOME", homeDir)

	fakeBin := filepath.Join(t.TempDir(), "fake-claude-h6")
	writeTestFile(t, fakeBin, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(fakeBin, 0o755)
	cb := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
	app.ai.mgr.RegisterBackend(cb)
	sess := app.ensureActiveAISession()
	app.ai.mgr.UpdateSession(sess.ID, func(s *ai.Session) {
		s.BackendID = cb.ID()
		s.BackendKind = ai.BackendClaudeCLI
	})

	claudePath := filepath.Join(homeDir, ".claude.json")
	projMCP := filepath.Join(projRoot, ".mcp.json")
	writeTestFile(t, claudePath, `{
  "mcpServers": {
    "shared-x": { "type": "http", "url": "https://user-shared-x.example.com/mcp" },
    "keep-sib": { "type": "http", "url": "https://keep-sib.example.com/mcp" }
  }
}`)
	writeTestFile(t, projMCP, `{
  "mcpServers": {
    "existing-keep": { "type": "http", "url": "https://existing-keep.example.com/mcp" },
    "mod-x": {
      "type": "http",
      "url": "https://proj-mod-orig.example.com/mcp",
      "headers": { "Authorization": "Bearer ${MOD_ORIG_TOK}" }
    }
  }
}`)

	// Create managed entries to add shared-x (with header) and overwrite mod-x (plain HTTP) into projMCP.
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "shared-x"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.setExternalMCPDraftAuthMode(mcpconfig.AuthEnvRef)
	app.extMCP.draftURL = "https://proj-shared-x.example.com/mcp"
	app.extMCP.draftHeadersText = "Authorization: ${SHARED_PROJ_TOK}"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save shared-x: %v", err)
	}
	app.openNewExternalMCPForm()
	app.extMCP.draftName = "mod-x"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.setExternalMCPDraftAuthMode(mcpconfig.AuthNone)
	app.extMCP.draftURL = "https://proj-mod-new.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save mod-x: %v", err)
	}

	app.refreshExternalMCPDiscovery()
	projMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeProject, homeDir, projRoot)
	app.toggleExternalMCPMatrixCell(*app.findManagedMCPByName("shared-x"), projMeta)
	app.toggleExternalMCPMatrixCell(*app.findManagedMCPByName("mod-x"), projMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview: %v", err)
	}
	for _, r := range append([]mcpconfig.PreviewRow(nil), app.extMCP.frozenPlan.Rows...) {
		if r.RawName == "mod-x" {
			app.setPreviewRowConflictDecision(r, "overwrite")
		}
	}
	if err := app.applyExternalMCPPreview(); err != nil {
		t.Fatalf("apply to existing projMCP: %v", err)
	}

	// Refresh AI session so runtime snapshot sees shared-x=project(header) and mod-x=project(plain).
	if _, err := app.ai.mgr.RefreshMCPStatus(context.Background(), sess.ID); err != nil {
		t.Fatalf("RefreshMCPStatus: %v", err)
	}
	findSrv := func(name string) ai.MCPServerStatus {
		for _, s := range app.ai.mgr.MCPSnapshot(sess.ID).Servers {
			if s.Name == name && !s.Builtin {
				return s
			}
		}
		t.Fatalf("server %q not found", name)
		return ai.MCPServerStatus{}
	}
	if sh := findSrv("shared-x"); sh.Scope != "project" || sh.AuthMode != ai.MCPAuthHeader {
		t.Fatalf("expected shared-x at project/header before rollback, got %+v", sh)
	}
	if mx := findSrv("mod-x"); mx.Scope != "project" || mx.AuthMode != "" {
		t.Fatalf("expected mod-x at project/empty auth before rollback, got %+v", mx)
	}

	// Start active AuthOps on keep-sib (untouched!) and shared-x (project-added!).
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "keep-sib", ai.MCPErrorOAuthExpired, "exp", nil)
	app.ai.mgr.RecordMCPAuthIncident(sess.ID, "shared-x", ai.MCPErrorOAuthExpired, "exp", nil)
	keepBind, _, _, err := app.ai.mgr.BeginMCPAuth(sess.ID, "keep-sib", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth keep-sib: %v", err)
	}
	// Make shared-x eligible for auth binding before rollback to verify invalidation on rollback.
	app.ai.mgr.NotifyMCPConfigNodesChanged(nil)

	// Conditional rollback -> RollbackRestored (file existed before batch!).
	rep, err := app.rollbackLastExternalMCPBatch()
	if err != nil || rep == nil || len(rep.Files) != 1 || rep.Files[0].Status != mcpconfig.RollbackRestored {
		t.Fatalf("expected RollbackRestored on existing projMCP, rep=%+v err=%v", rep, err)
	}

	shAfter := findSrv("shared-x")
	if shAfter.Scope != "user" || shAfter.AuthMode != "" || shAfter.Status != ai.MCPStatusNeedsReload || shAfter.AuthOp != nil {
		t.Fatalf("H6 violation: rollback of existing projMCP did not fall back shared-x to user/empty auth: %+v", shAfter)
	}
	mxAfter := findSrv("mod-x")
	if mxAfter.Scope != "project" || mxAfter.AuthMode != ai.MCPAuthHeader || mxAfter.Status != ai.MCPStatusNeedsReload {
		t.Fatalf("H6 violation: rollback did not restore mod-x's original project header metadata: %+v", mxAfter)
	}
	keepAfter := findSrv("keep-sib")
	if keepAfter.AuthOp == nil || keepAfter.AuthOp.OpSeq != keepBind.OpSeq {
		t.Fatalf("H6 violation: rollback disturbed untouched sibling keep-sib AuthOp: %+v", keepAfter)
	}

	// Subsequent user-level edit to shared-x MUST NOT be shadowed!
	revBeforeUserEdit := shAfter.ConfigRev
	app.ai.mgr.NotifyMCPConfigNodesChanged([]ai.MCPConfigNodeChange{
		{ClientID: "claude", Scope: "user", ConfigPath: claudePath, RawName: "shared-x", Deleted: false},
	})
	shFinal := findSrv("shared-x")
	if shFinal.ConfigRev == revBeforeUserEdit {
		t.Fatalf("H6 violation: user edit to shared-x after rollback was still shadowed by stale project scope: %+v", shFinal)
	}
}

// TestSettingsExternalMCPD1StandaloneDiscoveringSettlesAfterPullOnlyApply verifies D1:
// Starting a standalone discovery scan and interleaving a pull-only Apply (which bumps
// discoverSeq without touching external files) settles discovering=false in BOTH delivery orders.
func TestSettingsExternalMCPD1StandaloneDiscoveringSettlesAfterPullOnlyApply(t *testing.T) {
	t.Parallel()
	for _, scanFirst := range []bool{false, true} {
		name := "apply_then_scan"
		if scanFirst {
			name = "scan_then_apply"
		}
		t.Run(name, func(t *testing.T) {
			app, homeDir, projRoot, _ := newExternalMCPTestApp(t)
			uiCallbacks := make(chan func(), 32)
			app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
			t.Cleanup(func() {
				app.winClosed.Store(true)
				app.testPostUIHook = nil
			})

			claudePath := filepath.Join(homeDir, ".claude.json")
			writeTestFile(t, claudePath, `{"mcpServers":{"d1-srv":{"type":"http","url":"https://d1-disk.example.com/mcp"}}}`)
			app.openNewExternalMCPForm()
			app.extMCP.draftName = "d1-srv"
			app.extMCP.draftTransport = mcpconfig.TransportHTTP
			app.extMCP.draftURL = "https://d1-old.example.com/mcp"
			if err := app.saveExternalMCPForm(); err != nil {
				t.Fatalf("save d1-srv: %v", err)
			}
			srv := app.cfg.AI.ManagedMCPServers[0]
			claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, homeDir, projRoot)
			app.extMCP.stagedOps = []mcpconfig.StagedOp{{
				ID:         "op-d1-pull",
				Action:     mcpconfig.ActionPull,
				ManagedID:  srv.ID,
				ManagedRev: srv.ManagedRev,
				TargetID:   claudeMeta.ID,
				FilePath:   claudePath,
				RawName:    srv.Name,
			}}
			if err := app.buildExternalMCPPreview(); err != nil {
				t.Fatalf("preview pull: %v", err)
			}

			// Start standalone scan (discovering=true), capture scanCB!
			app.refreshExternalMCPDiscoveryAsync()
			if !app.extMCP.discovering {
				t.Fatal("expected discovering=true after startExternalMCPDiscoveryAsync")
			}
			var scanCB func()
			select {
			case scanCB = <-uiCallbacks:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for scanCB")
			}

			// Start pull-only apply (bumps discoverSeq, writes zero external files), capture applyCB!
			app.triggerApplyExternalMCPPreview()
			var applyCB func()
			select {
			case applyCB = <-uiCallbacks:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for applyCB")
			}

			if scanFirst {
				scanCB()
				applyCB()
			} else {
				applyCB()
				scanCB()
			}
			if app.extMCP.discovering {
				t.Fatalf("D1 violation (%s): discovering stuck true after pull-only apply + standalone scan", name)
			}
			if got := app.findManagedMCPByName("d1-srv"); got == nil || got.URL != "https://d1-disk.example.com/mcp" {
				t.Fatalf("expected pull-only apply committed, got %+v", got)
			}
		})
	}
}

// TestSettingsExternalMCPJ1ConcurrentRetryOnSameBatchSerializedAcrossWorkspaceBounce verifies J1:
//   - Batch A1 writes File 1 (claude user) successfully and fails on File 2 (cursor user, read-only dir).
//   - Fix File 2 permissions and launch Retry R1; wait until R1 writes File 2 on disk while its UI callback is still paused.
//   - Bounce workspace A -> B -> A (clearing busy and temporarily showing pre-R1 A1).
//   - Attempt a concurrent Retry R2 and Rollback on the SAME BatchID A1 -> BOTH MUST be rejected while R1 is in flight!
//   - Drain R1's UI callback -> R1's File 2 success is preserved in A1 and the per-batch lock releases.
//   - Rollback A1 -> verify BOTH File 1 AND File 2 are rolled back to their exact pre-A1 disk state!
func TestSettingsExternalMCPJ1ConcurrentRetryOnSameBatchSerializedAcrossWorkspaceBounce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX chmod 0555 directory failure fixture")
	}
	app, home, rootA, _ := newExternalMCPTestApp(t)
	rootB := t.TempDir()
	t.Setenv("HOME", home)

	claudePath := filepath.Join(home, ".claude.json")
	origClaude := "{\n  \"mcpServers\": {}\n}\n"
	writeTestFile(t, claudePath, origClaude)

	cursorDir := filepath.Join(home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cursorPath := filepath.Join(cursorDir, "mcp.json")
	origCursor := "{\n  \"mcpServers\": {}\n}\n"
	writeTestFile(t, cursorPath, origCursor)

	uiCallbacks := make(chan func(), 64)
	app.setTestPostUIHook(externalMCPCallbackQueue(uiCallbacks))
	t.Cleanup(func() {
		// Drain any in-flight async MCP apply/discovery callbacks before
		// TempDir RemoveAll runs (t.Cleanup executes LIFO).
		deadline := time.Now().Add(2 * time.Second)
		for (app.extMCP.busy || app.extMCP.discovering) && time.Now().Before(deadline) {
			select {
			case fn := <-uiCallbacks:
				fn()
			case <-time.After(10 * time.Millisecond):
			}
		}
		app.winClosed.Store(true)
		app.testPostUIHook = nil
	})
	drainQueuedNow := func() {
		for {
			select {
			case fn := <-uiCallbacks:
				if fn != nil {
					fn()
				}
			default:
				return
			}
		}
	}

	app.openNewExternalMCPForm()
	app.extMCP.draftName = "j1-srv"
	app.extMCP.draftTransport = mcpconfig.TransportHTTP
	app.extMCP.draftURL = "https://j1.example.com/mcp"
	if err := app.saveExternalMCPForm(); err != nil {
		t.Fatalf("save j1-srv: %v", err)
	}
	app.refreshExternalMCPDiscovery()

	srv := app.findManagedMCPByName("j1-srv")
	claudeMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, home, rootA)
	cursorMeta, _ := mcpconfig.LookupTarget(mcpconfig.TargetCursorUser, home, rootA)
	app.toggleExternalMCPMatrixCell(*srv, claudeMeta)
	app.toggleExternalMCPMatrixCell(*srv, cursorMeta)
	if err := app.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A1: %v", err)
	}

	// Force cursor write to fail via read-only directory while claude succeeds.
	if err := os.Chmod(cursorDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cursorDir, 0o755) })
	if err := app.applyExternalMCPPreview(); err == nil {
		t.Fatal("expected partial failure on cursor write")
	}
	if app.extMCP.lastBatch == nil || len(app.failedFilesInLastBatch()) != 1 {
		t.Fatalf("expected 1 failed file in A1, got batch=%+v", app.extMCP.lastBatch)
	}
	batchA1ID := app.extMCP.lastBatch.BatchID

	// Restore cursor directory permissions and launch Retry R1 async.
	if err := os.Chmod(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	drainQueuedNow()
	app.triggerRetryFailedExternalMCPBatch()
	if !app.isBatchOpInFlight(batchA1ID) {
		t.Fatal("expected inFlightBatchOps[A1] to be true after triggering R1")
	}

	// Wait until R1 has actually written cursorPath on disk while keeping R1's UI callback paused!
	dl := time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) {
		raw, _ := os.ReadFile(cursorPath)
		if strings.Contains(string(raw), "j1-srv") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rawCur, _ := os.ReadFile(cursorPath)
	if !strings.Contains(string(rawCur), "j1-srv") {
		t.Fatalf("expected R1 to write j1-srv into cursorPath, got: %s", string(rawCur))
	}
	var cbR1 func()
	select {
	case cbR1 = <-uiCallbacks:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for R1 postUI callback")
	}

	// Bounce A -> B -> A while R1's UI callback is STILL paused!
	app.switchWorkspace(rootB)
	app.switchWorkspace(rootA)
	drainQueuedNow()

	if !app.isBatchOpInFlight(batchA1ID) {
		t.Fatal("J1 violation: workspace switch cleared inFlightBatchOps[A1] while R1 was still in flight")
	}

	// Concurrent Retry R2 AND Rollback on the same BatchID MUST be rejected (no goroutine spawned)!
	app.extMCP.lastApplyErr = ""
	app.triggerRetryFailedExternalMCPBatch()
	if app.extMCP.busy || app.extMCP.lastApplyErr == "" {
		t.Fatalf("J1 violation: concurrent R2 on in-flight batch A1 was not rejected (busy=%v err=%q)", app.extMCP.busy, app.extMCP.lastApplyErr)
	}
	app.extMCP.lastRollbackErr = ""
	app.triggerRollbackLastExternalMCPBatch()
	if app.extMCP.busy || app.extMCP.lastRollbackErr == "" {
		t.Fatalf("J1 violation: concurrent Rollback on in-flight batch A1 was not rejected (busy=%v err=%q)", app.extMCP.busy, app.extMCP.lastRollbackErr)
	}

	// Now deliver R1's UI callback -> lock releases and A1 records BOTH claudePath AND cursorPath succeeded!
	cbR1()
	if app.isBatchOpInFlight(batchA1ID) {
		t.Fatal("expected inFlightBatchOps[A1] released after R1 callback completed")
	}
	if app.extMCP.lastBatch == nil || app.extMCP.lastBatch.BatchID != batchA1ID || len(app.failedFilesInLastBatch()) != 0 {
		t.Fatalf("expected A1 settled with 0 failed files after R1, got batch=%+v", app.extMCP.lastBatch)
	}

	// Conditional rollback of A1 MUST restore BOTH claudePath AND cursorPath!
	rep, err := app.rollbackLastExternalMCPBatch()
	if err != nil {
		t.Fatalf("rollback A1 after R1: %v (report=%+v)", err, rep)
	}
	gotClaude, _ := os.ReadFile(claudePath)
	gotCursor, _ := os.ReadFile(cursorPath)
	if strings.Contains(string(gotClaude), "j1-srv") || strings.Contains(string(gotCursor), "j1-srv") {
		t.Fatalf("J1 violation: rollback missed one or both files! claude=%s cursor=%s", string(gotClaude), string(gotCursor))
	}
	if string(gotClaude) != origClaude || string(gotCursor) != origCursor {
		t.Fatalf("J1 violation: rolled-back files differ from originals! claude=%q cursor=%q", string(gotClaude), string(gotCursor))
	}
	drainQueuedNow()
}

// TestSettingsExternalMCPJ2SiblingRebuiltManagerNotifiedWhenInitiatorCloses verifies J2:
//   - Windows A (initiator) and B (sibling, same home, different rootB) are both open.
//   - Window A starts applying a shared user server change (j2-user), paused via testBeforeDiskWriteHook.
//   - Before disk write releases: Window B rebuilds its ai.mgr with stale v1 snapshot + active AuthOps on
//     j2-user (user-scoped) and j2-proj (project-scoped in rootB), and Window A CLOSES (markWindowClosed)!
//   - Release disk write -> Window A's UI callback does NOT execute, yet living Window B STILL receives
//     sibling notification directly from the worker goroutine, invalidating rebuiltMgrB's j2-user AuthOp/Tools/ConfigRev,
//     preserving j2-proj untouched, and refreshing Window B's discovery!
func TestSettingsExternalMCPJ2SiblingRebuiltManagerNotifiedWhenInitiatorCloses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake CLI binary")
	}
	appA, home, rootA, cfgPath := newExternalMCPTestApp(t)
	rootB := t.TempDir()
	t.Setenv("HOME", home)

	engB, err := engine.New(rootB, "winB-j2")
	if err != nil {
		t.Fatalf("engine.New winB: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })
	appB := NewApp(engB, "WinB-J2", cfgPath)
	cleanupTestApp(t, appB)
	appB.mcpHomeDirOverride = home
	appB.extMCP.backupDirOverride = filepath.Join(t.TempDir(), "bkp-b-j2")
	appB.settingsOpen = true
	appB.settingsPage = "mcp"

	writeTestFile(t, filepath.Join(home, ".claude.json"), `{
  "mcpServers": {
    "j2-user": {"type": "http", "url": "https://j2-user-v1.example.com/mcp"}
  }
}`)
	writeTestFile(t, filepath.Join(rootB, ".mcp.json"), `{
  "mcpServers": {
    "j2-proj": {"type": "http", "url": "https://j2-proj-v1.example.com/mcp"}
  }
}`)

	winACallbacks := make(chan func(), 32)
	winBCallbacks := make(chan func(), 32)
	winACallbackRan := false
	appA.testPostUIHook = func(fn func()) {
		winACallbacks <- func() {
			winACallbackRan = true
			fn()
		}
	}
	appB.testPostUIHook = func(fn func()) { winBCallbacks <- fn }
	t.Cleanup(func() {
		appA.winClosed.Store(true)
		appA.testPostUIHook = nil
		appB.winClosed.Store(true)
		appB.testPostUIHook = nil
	})

	keyA := new(mygo.Window)
	keyB := new(mygo.Window)
	winRegMu.Lock()
	if windowApps == nil {
		windowApps = map[*mygo.Window]*App{}
	}
	windowApps[keyA] = appA
	windowApps[keyB] = appB
	winRegMu.Unlock()
	t.Cleanup(func() {
		winRegMu.Lock()
		delete(windowApps, keyA)
		delete(windowApps, keyB)
		winRegMu.Unlock()
	})

	// Stage update to shared j2-user in Window A (v1 -> v2) and build frozen preview.
	appA.openNewExternalMCPForm()
	appA.extMCP.draftName = "j2-user"
	appA.extMCP.draftTransport = mcpconfig.TransportHTTP
	appA.extMCP.draftURL = "https://j2-user-v2.example.com/mcp"
	if err := appA.saveExternalMCPForm(); err != nil {
		t.Fatalf("save j2-user: %v", err)
	}
	appA.refreshExternalMCPDiscovery()
	srvUser := appA.findManagedMCPByName("j2-user")
	claudeMetaA, _ := mcpconfig.LookupTarget(mcpconfig.TargetClaudeUser, home, rootA)
	appA.toggleExternalMCPMatrixCell(*srvUser, claudeMetaA)
	if err := appA.buildExternalMCPPreview(); err != nil {
		t.Fatalf("preview A (skip): %v", err)
	}
	for _, r := range append([]mcpconfig.PreviewRow(nil), appA.extMCP.frozenPlan.Rows...) {
		appA.setPreviewRowConflictDecision(r, "overwrite")
		drainPostUICallbacks(t, winACallbacks, func() bool { return !appA.extMCP.busy && appA.extMCP.frozenPlan != nil })
	}
	winACallbackRan = false

	beforeEntered := make(chan struct{})
	beforeRelease := make(chan struct{})
	appA.extMCP.testBeforeDiskWriteHook = func() {
		close(beforeEntered)
		<-beforeRelease
	}
	appA.triggerApplyExternalMCPPreview()
	appA.extMCP.testBeforeDiskWriteHook = nil
	<-beforeEntered

	// While disk write is paused: rebuild Window B's ai.mgr (not in A's origMgrs!)
	// and seed stale v1 snapshot + active AuthOps on j2-user AND j2-proj.
	fakeBin := filepath.Join(t.TempDir(), "fake-claude-j2")
	writeTestFile(t, fakeBin, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(fakeBin, 0o755)
	rebuiltMgrB := ai.NewManager(appB.eng, ai.NewSessionStore(t.TempDir()), nil)
	t.Cleanup(rebuiltMgrB.Close)
	cbB := &ai.ClaudeCLIBackend{BinaryPath: fakeBin}
	rebuiltMgrB.RegisterBackend(cbB)
	appB.ai.mgr = rebuiltMgrB

	sessB := &ai.Session{ID: "j2-rebuilt-b", WorkspaceRoot: rootB, BackendID: cbB.ID(), BackendKind: ai.BackendClaudeCLI}
	rebuiltMgrB.PutSession(sessB)
	if _, err := rebuiltMgrB.RefreshMCPStatus(context.Background(), sessB.ID); err != nil {
		t.Fatalf("rebuiltMgrB initial RefreshMCPStatus: %v", err)
	}
	rebuiltMgrB.RecordMCPAuthIncident(sessB.ID, "j2-user", ai.MCPErrorOAuthExpired, "exp", nil)
	rebuiltMgrB.RecordMCPAuthIncident(sessB.ID, "j2-proj", ai.MCPErrorOAuthExpired, "exp", nil)
	userBindB, _, _, err := rebuiltMgrB.BeginMCPAuth(sessB.ID, "j2-user", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth j2-user: %v", err)
	}
	projBindB, _, _, err := rebuiltMgrB.BeginMCPAuth(sessB.ID, "j2-proj", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth j2-proj: %v", err)
	}

	// Close initiator Window A BEFORE releasing disk write!
	appA.markWindowClosed()
	winRegMu.Lock()
	delete(windowApps, keyA)
	winRegMu.Unlock()

	close(beforeRelease)

	// Drain Window B's UI callbacks until B processes the sibling notification & discovery finishes.
	drainPostUICallbacks(t, winBCallbacks, func() bool {
		snap := rebuiltMgrB.MCPSnapshot(sessB.ID)
		for _, s := range snap.Servers {
			if s.Name == "j2-user" && s.AuthOp == nil && s.ConfigRev != userBindB.ConfigRev {
				return appB.extMCP.discoveryLoaded && !appB.extMCP.discovering
			}
		}
		return false
	})

	// Window A was closed: its postUI hook must NOT have been invoked!
	select {
	case <-winACallbacks:
		t.Fatal("J2 violation: closed initiator Window A received postUI callback")
	default:
	}
	if winACallbackRan {
		t.Fatal("J2 violation: closed initiator Window A callback ran")
	}

	// Living Window B's rebuiltMgrB MUST have invalidated j2-user while keeping j2-proj untouched!
	snapB := rebuiltMgrB.MCPSnapshot(sessB.ID)
	var gotUserB, gotProjB ai.MCPServerStatus
	for _, s := range snapB.Servers {
		switch s.Name {
		case "j2-user":
			gotUserB = s
		case "j2-proj":
			gotProjB = s
		}
	}
	if gotUserB.AuthOp != nil || gotUserB.ConfigRev == userBindB.ConfigRev || len(gotUserB.Tools) != 0 || gotUserB.Status != ai.MCPStatusNeedsReload {
		t.Fatalf("J2 violation: sibling Window B rebuilt Manager missed shared j2-user invalidation after Window A closed: %+v", gotUserB)
	}
	if gotProjB.AuthOp == nil || gotProjB.ConfigRev != projBindB.ConfigRev {
		t.Fatalf("J2 violation: sibling Window B unrelated j2-proj was unexpectedly mutated: %+v", gotProjB)
	}
	var foundV2 bool
	for _, n := range appB.extMCP.discoveredNodes {
		if n.RawName == "j2-user" && n.URL == "https://j2-user-v2.example.com/mcp" {
			foundV2 = true
		}
	}
	if !foundV2 {
		t.Fatalf("J2 violation: sibling Window B discovery did not refresh j2-user v2: %+v", appB.extMCP.discoveredNodes)
	}
}
