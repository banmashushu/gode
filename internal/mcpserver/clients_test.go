package mcpserver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"gode/internal/mcpconfig"
)

func TestFourClientInstallDetectUpdateAndUninstall(t *testing.T) {
	home := t.TempDir()
	const targetURL = "http://127.0.0.1:64345/mcp"

	// Pre-populate realistic existing user configs across all 4 clients.
	claudePath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudePath, []byte(`{
  "numStartups": 42,
  "mcpServers": {
    "idea": { "type": "sse", "url": "http://127.0.0.1:64342/sse" },
    "gode": { "command": "/old/path/gode", "args": ["--mcp", "/some/single/project"] }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(codexDir, "config.toml")
	origCodex := `# User Codex Config
model = "gpt-5"

[mcp_servers.gendo]
url = "https://gendo.chowbus.com/mcp"

[mcp_servers.chowbus]
command = "chowbus"
args = ["mcp"]
`
	if err := os.WriteFile(codexPath, []byte(origCodex), 0o644); err != nil {
		t.Fatal(err)
	}

	// Cursor exists with a 0-byte empty mcp.json (mirrors real empty files).
	cursorDir := filepath.Join(home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cursorDir, "mcp.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// Legacy Antigravity desktop dir exists alongside modern ~/.gemini/config.
	agyLegacyDir := filepath.Join(home, ".gemini", "antigravity")
	if err := os.MkdirAll(agyLegacyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Initial detection: Claude has stale stdio config; Codex/Cursor/Antigravity unregistered.
	before := DetectMCPClients(home, targetURL)
	if len(before) != 4 {
		t.Fatalf("expected 4 clients, got %d", len(before))
	}
	byID := func(list []ClientStatus) map[string]ClientStatus {
		m := make(map[string]ClientStatus, len(list))
		for _, s := range list {
			m[s.ID] = s
		}
		return m
	}
	bMap := byID(before)
	if !bMap["claude"].Registered || bMap["claude"].MatchesCurrent {
		t.Fatalf("expected claude stale stdio config (Registered=true, MatchesCurrent=false), got %+v", bMap["claude"])
	}
	for _, id := range []string{"codex", "cursor", "antigravity"} {
		if bMap[id].Registered || bMap[id].MatchesCurrent {
			t.Fatalf("expected %s unregistered initially, got %+v", id, bMap[id])
		}
	}

	// 2. Install all 4 clients.
	for _, id := range []string{"claude", "codex", "cursor", "antigravity"} {
		if _, err := InstallMCPClient(home, id, targetURL); err != nil {
			t.Fatalf("InstallMCPClient(%s): %v", id, err)
		}
	}

	after := byID(DetectMCPClients(home, targetURL))
	for _, id := range []string{"claude", "codex", "cursor", "antigravity"} {
		if !after[id].Registered || !after[id].MatchesCurrent {
			t.Fatalf("expected %s registered & matching %s, got %+v", id, targetURL, after[id])
		}
	}

	// Verify ~/.claude.json preserved numStartups & idea while upgrading gode to HTTP.
	claudeData, _ := os.ReadFile(claudePath)
	var claudeObj map[string]any
	if err := json.Unmarshal(claudeData, &claudeObj); err != nil {
		t.Fatalf("parse claude.json: %v", err)
	}
	if int(claudeObj["numStartups"].(float64)) != 42 {
		t.Fatalf("claude.json lost numStartups: %+v", claudeObj)
	}
	claudeServers := claudeObj["mcpServers"].(map[string]any)
	if _, ok := claudeServers["idea"]; !ok {
		t.Fatalf("claude.json lost sibling server 'idea'")
	}
	godeClaude := claudeServers["gode"].(map[string]any)
	if godeClaude["type"] != "http" || godeClaude["url"] != targetURL {
		t.Fatalf("unexpected claude gode entry: %+v", godeClaude)
	}

	// Verify ~/.codex/config.toml preserved comments & sibling servers and appended [mcp_servers.gode].
	codexData, _ := os.ReadFile(codexPath)
	codexStr := string(codexData)
	for _, keep := range []string{"# User Codex Config", `model = "gpt-5"`, "[mcp_servers.gendo]", "[mcp_servers.chowbus]", "[mcp_servers.gode]", targetURL} {
		if !strings.Contains(codexStr, keep) {
			t.Fatalf("codex config.toml missing %q:\n%s", keep, codexStr)
		}
	}
	// Re-installing Codex is idempotent (no duplicate [mcp_servers.gode] blocks).
	if _, err := InstallMCPClient(home, "codex", targetURL); err != nil {
		t.Fatalf("idempotent codex install: %v", err)
	}
	codexData2, _ := os.ReadFile(codexPath)
	if strings.Count(string(codexData2), "[mcp_servers.gode]") != 1 {
		t.Fatalf("expected exactly one [mcp_servers.gode] table, got:\n%s", string(codexData2))
	}

	// Verify Antigravity wrote both modern ~/.gemini/config/mcp_config.json and legacy ~/.gemini/antigravity/mcp_config.json.
	for _, p := range []string{
		filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"),
	} {
		reg, detail := inspectJSONMCPServer(p)
		if !reg || detail != targetURL {
			t.Fatalf("antigravity config %s = (%v, %q), want (true, %q)", p, reg, detail, targetURL)
		}
	}

	// 3. Uninstall all 4 clients and verify siblings/comments remain intact.
	for _, id := range []string{"claude", "codex", "cursor", "antigravity"} {
		if _, err := UninstallMCPClient(home, id); err != nil {
			t.Fatalf("UninstallMCPClient(%s): %v", id, err)
		}
	}
	removed := byID(DetectMCPClients(home, targetURL))
	for _, id := range []string{"claude", "codex", "cursor", "antigravity"} {
		if removed[id].Registered {
			t.Fatalf("expected %s unregistered after uninstall, got %+v", id, removed[id])
		}
	}
	codexAfterRemove, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(codexAfterRemove), "[mcp_servers.gendo]") || !strings.Contains(string(codexAfterRemove), "# User Codex Config") {
		t.Fatalf("uninstall codex corrupted existing config:\n%s", string(codexAfterRemove))
	}
	claudeAfterRemove, _ := os.ReadFile(claudePath)
	if !strings.Contains(string(claudeAfterRemove), `"idea"`) {
		t.Fatalf("uninstall claude corrupted sibling server 'idea'")
	}
}

func TestInstallCodexSingleQuotedDottedAndPreservedFields(t *testing.T) {
	const targetURL = "http://127.0.0.1:64345/mcp"

	t.Run("single quoted table preserves enabled comments and http_headers subtable", func(t *testing.T) {
		home := t.TempDir()
		codexDir := filepath.Join(home, ".codex")
		if err := os.MkdirAll(codexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		codexPath := filepath.Join(codexDir, "config.toml")
		orig := `# Global Codex config
model = "gpt-5"

# Keep gode custom flags intact
[mcp_servers.'gode']
enabled = false # intentionally disabled
startup_timeout_sec = 30
url = 'http://127.0.0.1:9999/mcp' # stale url

[mcp_servers.'gode'.http_headers]
X-Workspace-Mode = "${GODE_MODE}"

[mcp_servers.other]
url = "https://other.example/mcp"
`
		if err := os.WriteFile(codexPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := InstallMCPClient(home, "codex", targetURL); err != nil {
			t.Fatalf("InstallMCPClient(codex): %v", err)
		}

		afterBytes, err := os.ReadFile(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		after := string(afterBytes)
		for _, want := range []string{
			"# Global Codex config",
			"# Keep gode custom flags intact",
			"[mcp_servers.'gode']",
			"enabled = false # intentionally disabled",
			"startup_timeout_sec = 30",
			`url = "http://127.0.0.1:64345/mcp" # stale url`,
			"[mcp_servers.'gode'.http_headers]",
			`X-Workspace-Mode = "${GODE_MODE}"`,
			"[mcp_servers.other]",
		} {
			if !strings.Contains(after, want) {
				t.Fatalf("codex config missing %q:\n%s", want, after)
			}
		}

		// Ensure DetectMCPClients recognizes the single-quoted gode section.
		var codexStatus ClientStatus
		for _, st := range DetectMCPClients(home, targetURL) {
			if st.ID == "codex" {
				codexStatus = st
			}
		}
		if !codexStatus.Registered || !codexStatus.MatchesCurrent {
			t.Fatalf("expected codex detected & matching, got %+v", codexStatus)
		}
	})

	t.Run("dotted key mcp_servers.gode.url updated in place", func(t *testing.T) {
		home := t.TempDir()
		codexDir := filepath.Join(home, ".codex")
		if err := os.MkdirAll(codexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		codexPath := filepath.Join(codexDir, "config.toml")
		orig := `# Dotted config
mcp_servers.gode.enabled = false
mcp_servers.gode.url = 'http://old.invalid'
mcp_servers.other.url = 'https://other.example/mcp'
`
		if err := os.WriteFile(codexPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := InstallMCPClient(home, "codex", targetURL); err != nil {
			t.Fatalf("InstallMCPClient(codex dotted): %v", err)
		}

		afterBytes, err := os.ReadFile(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := toml.Unmarshal(afterBytes, &doc); err != nil {
			t.Fatalf("patched dotted TOML invalid: %v\n%s", err, string(afterBytes))
		}
		gode := doc["mcp_servers"].(map[string]any)["gode"].(map[string]any)
		if gode["url"] != targetURL || gode["enabled"] != false {
			t.Fatalf("unexpected gode entry: %+v", gode)
		}
		if !strings.Contains(string(afterBytes), "# Dotted config") {
			t.Fatalf("comment lost:\n%s", string(afterBytes))
		}

		// Uninstall cleanly removes dotted gode keys without touching sibling.
		if _, err := UninstallMCPClient(home, "codex"); err != nil {
			t.Fatalf("UninstallMCPClient(codex dotted): %v", err)
		}
		removedBytes, _ := os.ReadFile(codexPath)
		var docAfter map[string]any
		if err := toml.Unmarshal(removedBytes, &docAfter); err != nil {
			t.Fatalf("removed dotted TOML invalid: %v\n%s", err, string(removedBytes))
		}
		servers := docAfter["mcp_servers"].(map[string]any)
		if _, exists := servers["gode"]; exists {
			t.Fatalf("gode dotted keys not removed:\n%s", string(removedBytes))
		}
		if servers["other"].(map[string]any)["url"] != "https://other.example/mcp" {
			t.Fatalf("sibling dotted server damaged:\n%s", string(removedBytes))
		}
	})
}

func TestInstallJSONPreserves64BitIntegersAndRejectsDuplicateKeys(t *testing.T) {
	const targetURL = "http://127.0.0.1:64345/mcp"

	t.Run("64-bit integer preserved verbatim", func(t *testing.T) {
		home := t.TempDir()
		claudePath := filepath.Join(home, ".claude.json")
		orig := `{
  "other": 9007199254740993,
  "mcpServers": {
    "idea": { "type": "sse", "url": "http://127.0.0.1:64342/sse" }
  }
}
`
		if err := os.WriteFile(claudePath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := InstallMCPClient(home, "claude", targetURL); err != nil {
			t.Fatalf("InstallMCPClient(claude): %v", err)
		}
		after, err := os.ReadFile(claudePath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(after), "9007199254740993") {
			t.Fatalf("64-bit integer lost precision in .claude.json:\n%s", string(after))
		}
	})

	t.Run("duplicate JSON keys rejected without modifying file", func(t *testing.T) {
		home := t.TempDir()
		cursorDir := filepath.Join(home, ".cursor")
		if err := os.MkdirAll(cursorDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cursorPath := filepath.Join(cursorDir, "mcp.json")
		dup := `{"mcpServers": {"a": {"url": "https://1.example"}, "a": {"url": "https://2.example"}}}`
		if err := os.WriteFile(cursorPath, []byte(dup), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := InstallMCPClient(home, "cursor", targetURL)
		if err == nil || !errors.Is(err, mcpconfig.ErrDuplicateJSONKey) {
			t.Fatalf("expected ErrDuplicateJSONKey, got %v", err)
		}
		after, _ := os.ReadFile(cursorPath)
		if string(after) != dup {
			t.Fatalf("duplicate-key file was modified on rejected install")
		}
	})
}

func TestAntigravityLegacyPathErrorReportedNotSwallowed(t *testing.T) {
	const targetURL = "http://127.0.0.1:64345/mcp"
	home := t.TempDir()

	legacyDir := filepath.Join(home, ".gemini", "antigravity")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Put malformed JSON in legacy mcp_config.json so legacy patch fails.
	legacyPath := filepath.Join(legacyDir, "mcp_config.json")
	if err := os.WriteFile(legacyPath, []byte(`{corrupted json`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Install must NOT swallow the legacy write error!
	_, err := InstallMCPClient(home, "antigravity", targetURL)
	if err == nil {
		t.Fatalf("expected InstallMCPClient(antigravity) to report legacy path error, got nil")
	}
	if !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("expected error to mention legacy path failure, got: %v", err)
	}

	// Uninstall must ALSO NOT swallow the legacy remove error!
	_, err = UninstallMCPClient(home, "antigravity")
	if err == nil {
		t.Fatalf("expected UninstallMCPClient(antigravity) to report legacy path error, got nil")
	}
	if !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("expected uninstall error to mention legacy path failure, got: %v", err)
	}
}

func TestSymlinkEscapeRejectedAndNewFilesUse0600(t *testing.T) {
	const targetURL = "http://127.0.0.1:64345/mcp"
	home := t.TempDir()
	outside := t.TempDir()

	outsideJSON := filepath.Join(outside, "victim.json")
	origJSON := `{"mcpServers":{"gode":{"url":"http://127.0.0.1:64345/mcp"}}}`
	if err := os.WriteFile(outsideJSON, []byte(origJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideTOML := filepath.Join(outside, "victim.toml")
	origTOML := "[mcp_servers.gode]\nurl = \"http://127.0.0.1:64345/mcp\"\n"
	if err := os.WriteFile(outsideTOML, []byte(origTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create symlinks escaping home for all 4 clients.
	if err := os.Symlink(outsideJSON, filepath.Join(home, ".claude.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, dir := range []string{
		filepath.Join(home, ".codex"),
		filepath.Join(home, ".cursor"),
		filepath.Join(home, ".gemini", "config"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideTOML, filepath.Join(home, ".codex", "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideJSON, filepath.Join(home, ".cursor", "mcp.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideJSON, filepath.Join(home, ".gemini", "config", "mcp_config.json")); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"claude", "codex", "cursor", "antigravity"} {
		if _, err := InstallMCPClient(home, id, targetURL); !errors.Is(err, mcpconfig.ErrSymlinkOutOfBounds) {
			t.Fatalf("InstallMCPClient(%s) expected ErrSymlinkOutOfBounds, got %v", id, err)
		}
		if _, err := UninstallMCPClient(home, id); !errors.Is(err, mcpconfig.ErrSymlinkOutOfBounds) {
			t.Fatalf("UninstallMCPClient(%s) expected ErrSymlinkOutOfBounds, got %v", id, err)
		}
	}

	// Verify outside files were NEVER modified.
	if got, _ := os.ReadFile(outsideJSON); string(got) != origJSON {
		t.Fatalf("outside JSON victim was modified via symlink: %s", string(got))
	}
	if got, _ := os.ReadFile(outsideTOML); string(got) != origTOML {
		t.Fatalf("outside TOML victim was modified via symlink: %s", string(got))
	}

	// Verify newly created client config files get 0600 permissions.
	freshHome := t.TempDir()
	p, err := InstallMCPClient(freshHome, "claude", targetURL)
	if err != nil {
		t.Fatalf("fresh InstallMCPClient(claude): %v", err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("newly created client config perm = %o, want 0600", info.Mode().Perm())
	}
}
