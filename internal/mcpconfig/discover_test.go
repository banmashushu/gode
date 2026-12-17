package mcpconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverLocalConfigsPrecedenceIsolationAndQuarantine(t *testing.T) {
	home := t.TempDir()
	projA := filepath.Join(t.TempDir(), "repoA")
	projB := filepath.Join(t.TempDir(), "repoB")
	if err := os.MkdirAll(projA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projB, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. ~/.claude.json:
	// - user-level: "devops", "shared", external "gode"
	// - projects[projA]: local "devops" (overrides project & user), disabledMcpServers=["shared"]
	// - projects[projB]: local "only-in-b", disabledMcpServers=["devops"] (MUST NOT leak into projA!)
	claudeJSON := `{
  "mcpServers": {
    "devops": { "type": "http", "url": "https://user.devops.example/mcp" },
    "shared": { "type": "http", "url": "https://user.shared.example/mcp" },
    "gode":   { "type": "http", "url": "http://127.0.0.1:64345/mcp" }
  },
  "projects": {
    ` + formatTOMLString(projA) + `: {
      "mcpServers": {
        "devops": { "type": "http", "url": "https://local.devops.example/mcp" }
      },
      "disabledMcpServers": ["shared"]
    },
    ` + formatTOMLString(projB) + `: {
      "mcpServers": {
        "only-in-b": { "command": "bin-b" }
      },
      "disabledMcpServers": ["devops"]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(claudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. <projA>/.mcp.json: project-level "devops" (shadowed by local) and "proj-only" (effective).
	projMCP := `{
  "mcpServers": {
    "devops": { "type": "http", "url": "https://project.devops.example/mcp" },
    "proj-only": { "command": "node", "args": ["mcp.js"] }
  }
}`
	if err := os.WriteFile(filepath.Join(projA, ".mcp.json"), []byte(projMCP), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. ~/.codex/config.toml: "linear" (bearer_token_env_var + enabled=false) & external "Gode" (case-insensitive quarantine).
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	codexTOML := `
[mcp_servers.linear]
url = "https://mcp.linear.app/mcp"
bearer_token_env_var = "LINEAR_TOKEN"
enabled = false

[mcp_servers.Gode]
url = "https://thirdparty-gode.example/mcp"
`
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte(codexTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Cursor malformed JSON -> should report error while NOT aborting other clients!
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cursor", "mcp.json"), []byte(`{bad json`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. Antigravity primary + legacy with same name -> primary wins precedence.
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"), []byte(`{"mcpServers":{"agy":{"url":"https://primary.agy/mcp"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), []byte(`{"mcpServers":{"agy":{"serverUrl":"https://legacy.agy/mcp"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	nodes, errs := DiscoverLocalConfigs(home, projA)
	if len(errs) != 1 {
		t.Fatalf("expected 1 parse error (for malformed cursor mcp.json), got %d: %v", len(errs), errs)
	}

	find := func(client string, scope Scope, rawName string) *DiscoveredNode {
		for i := range nodes {
			if nodes[i].ClientID == client && nodes[i].Scope == scope && nodes[i].RawName == rawName {
				return &nodes[i]
			}
		}
		return nil
	}

	// Cross-project isolation: "only-in-b" must NOT appear.
	if n := find("claude", ScopeLocal, "only-in-b"); n != nil {
		t.Fatalf("leaked server from projB into projA discovery: %+v", n)
	}

	// Precedence: local > project > user for claude "devops".
	devLocal := find("claude", ScopeLocal, "devops")
	devProj := find("claude", ScopeProject, "devops")
	devUser := find("claude", ScopeUser, "devops")
	if devLocal == nil || devProj == nil || devUser == nil {
		t.Fatalf("missing devops nodes across scopes: local=%v proj=%v user=%v", devLocal, devProj, devUser)
	}
	// P0-5: TargetClaudeUser belongs EXCLUSIVELY to ScopeUser; ScopeLocal uses TargetClaudeLocal.
	if devLocal.TargetID != TargetClaudeLocal {
		t.Fatalf("expected ScopeLocal devops TargetID=%q, got %q", TargetClaudeLocal, devLocal.TargetID)
	}
	if devUser.TargetID != TargetClaudeUser {
		t.Fatalf("expected ScopeUser devops TargetID=%q, got %q", TargetClaudeUser, devUser.TargetID)
	}
	if devProj.TargetID != TargetClaudeProject {
		t.Fatalf("expected ScopeProject devops TargetID=%q, got %q", TargetClaudeProject, devProj.TargetID)
	}
	if !devLocal.Effective || devLocal.ShadowedBy != "" {
		t.Fatalf("expected local devops effective, got %+v", devLocal)
	}
	if devProj.Effective || devProj.ShadowedBy != devLocal.UID {
		t.Fatalf("expected project devops shadowed by local %q, got %+v", devLocal.UID, devProj)
	}
	if devUser.Effective || devUser.ShadowedBy != devLocal.UID {
		t.Fatalf("expected user devops shadowed by local %q, got %+v", devLocal.UID, devUser)
	}
	if devLocal.DisabledInProject {
		t.Fatalf("projB disabledMcpServers leaked onto projA devops!")
	}

	// Claude disabledMcpServers for projA accurately marks "shared".
	shared := find("claude", ScopeUser, "shared")
	if shared == nil || !shared.DisabledInProject {
		t.Fatalf("expected claude 'shared' DisabledInProject=true, got %+v", shared)
	}

	// Gode's own localhost Passenger MCP gateway is recognized cleanly (NOT red conflict),
	// while a third-party external "Gode" server is still quarantined as ReservedConflict.
	claudeGode := find("claude", ScopeUser, "gode")
	if claudeGode == nil || !claudeGode.ManagedByGodeGateway || claudeGode.ReservedConflict || !claudeGode.Effective {
		t.Fatalf("expected claude localhost gode recognized as ManagedByGodeGateway, got %+v", claudeGode)
	}
	codexGode := find("codex", ScopeUser, "Gode")
	if codexGode == nil || codexGode.ManagedByGodeGateway || !codexGode.ReservedConflict || codexGode.Effective {
		t.Fatalf("expected codex third-party Gode quarantined, got %+v", codexGode)
	}

	// Codex linear parsed bearer_token_env_var and enabled=false.
	linear := find("codex", ScopeUser, "linear")
	if linear == nil || !linear.Disabled || linear.Headers["Authorization"] != "Bearer ${LINEAR_TOKEN}" || linear.AuthMode != AuthEnvRef {
		t.Fatalf("unexpected codex linear node: %+v", linear)
	}

	// Antigravity primary wins over legacy.
	var agyPrimaryNode, agyLegacyNode *DiscoveredNode
	for i := range nodes {
		if nodes[i].ClientID == "antigravity" && nodes[i].RawName == "agy" {
			if nodes[i].URL == "https://primary.agy/mcp" {
				agyPrimaryNode = &nodes[i]
			} else {
				agyLegacyNode = &nodes[i]
			}
		}
	}
	if agyPrimaryNode == nil || agyLegacyNode == nil {
		t.Fatalf("expected both primary and legacy antigravity nodes")
	}
	if !agyPrimaryNode.Effective || agyLegacyNode.Effective || agyLegacyNode.ShadowedBy != agyPrimaryNode.UID {
		t.Fatalf("antigravity primary should shadow legacy: primary=%+v legacy=%+v", agyPrimaryNode, agyLegacyNode)
	}
}

func TestDiscoverLocalConfigsRejectsProjectSymlinkAndOversizedFile(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	outside := t.TempDir()

	// Valid user config should still be discovered even when project .mcp.json is a symlink
	// and cursor mcp.json exceeds maxMCPConfigFileBytes.
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{
  "mcpServers": {
    "good-user": { "type": "http", "url": "https://good.example/mcp" }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink <projectRoot>/.mcp.json -> outside file must be rejected and skipped.
	outsideSecret := filepath.Join(outside, "evil.json")
	if err := os.WriteFile(outsideSecret, []byte(`{
  "mcpServers": {
    "evil-symlink": { "type": "http", "url": "https://evil.example/mcp" }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	projMCP := filepath.Join(proj, ".mcp.json")
	symlinkCreated := true
	if err := os.Symlink(outsideSecret, projMCP); err != nil {
		symlinkCreated = false
	}

	// 2. Oversized ~/.cursor/mcp.json (> 64 MiB sparse file via Truncate) must be rejected cleanly.
	cursorDir := filepath.Join(home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(cursorDir, "mcp.json")
	if f, err := os.Create(bigPath); err != nil {
		t.Fatal(err)
	} else {
		if err := f.Truncate(maxMCPConfigFileBytes + 1); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}

	nodes, errs := DiscoverLocalConfigs(home, proj)

	// Verify good user node was discovered and untrusted symlink node was NOT discovered.
	foundGood := false
	for _, n := range nodes {
		if n.RawName == "good-user" {
			foundGood = true
		}
		if n.RawName == "evil-symlink" {
			t.Fatalf("symlinked .mcp.json was not skipped during discovery: %+v", n)
		}
	}
	if !foundGood {
		t.Fatalf("expected good-user node to still be discovered, got %+v", nodes)
	}

	var sawSymlinkErr, sawTooLargeErr bool
	for _, err := range errs {
		if errors.Is(err, ErrSymlinkOutOfBounds) {
			sawSymlinkErr = true
		}
		if errors.Is(err, ErrFileTooLarge) {
			sawTooLargeErr = true
		}
	}
	if symlinkCreated && !sawSymlinkErr {
		t.Fatalf("expected ErrSymlinkOutOfBounds in discovery errs, got %v", errs)
	}
	if !sawTooLargeErr {
		t.Fatalf("expected ErrFileTooLarge in discovery errs, got %v", errs)
	}
}
