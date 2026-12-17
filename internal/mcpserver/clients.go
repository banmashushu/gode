package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"gode/internal/mcpconfig"
)

// ClientStatus describes Gode MCP registration status for one external AI client.
type ClientStatus struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	ConfigPath     string `json:"config_path"`
	ClientPresent  bool   `json:"client_present"`
	Registered     bool   `json:"registered"`
	MatchesCurrent bool   `json:"matches_current"`
	CurrentDetail  string `json:"current_detail,omitempty"`
}

// ClientConfigSnippetJSON returns a clean, global, multi-project MCP client
// configuration snippet pointing at Gode's fixed localhost Streamable HTTP endpoint.
func ClientConfigSnippetJSON(mcpURL string) string {
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"gode": map[string]any{
				"type": "http",
				"url":  mcpURL,
			},
		},
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return string(b)
}

// DetectMCPClients inspects local Claude Code, Codex, Cursor, and Antigravity
// configurations under homeDir (defaulting to os.UserHomeDir) and reports
// whether each client is registered against targetURL.
func DetectMCPClients(homeDir, targetURL string) []ClientStatus {
	home := resolveHomeDir(homeDir)
	targetURL = strings.TrimSpace(targetURL)

	out := []ClientStatus{
		detectJSONClient(home, "claude", "Claude Code", filepath.Join(home, ".claude.json"), filepath.Join(home, ".claude"), targetURL),
		detectCodexClient(home, targetURL),
		detectJSONClient(home, "cursor", "Cursor", filepath.Join(home, ".cursor", "mcp.json"), filepath.Join(home, ".cursor"), targetURL),
		detectAntigravityClient(home, targetURL),
	}
	return out
}

// InstallMCPClient registers Gode's global Streamable HTTP MCP endpoint into
// clientID ("claude", "codex", "cursor", or "antigravity") without disturbing
// existing servers, settings, 64-bit JSON numbers, or TOML comments/subtables.
// Returns the updated primary path.
func InstallMCPClient(homeDir, clientID, mcpURL string) (string, error) {
	home := resolveHomeDir(homeDir)
	if home == "" {
		return "", fmt.Errorf("cannot locate user home directory")
	}
	mcpURL = strings.TrimSpace(mcpURL)
	if mcpURL == "" {
		return "", fmt.Errorf("MCP gateway URL is empty")
	}

	opts := mcpconfig.PatchOptions{
		NewFilePerm:  0o600,
		AllowedRoots: []string{home},
	}
	switch strings.ToLower(strings.TrimSpace(clientID)) {
	case "claude":
		p := filepath.Join(home, ".claude.json")
		_, err := mcpconfig.PatchJSONMCPFile(p, []mcpconfig.JSONServerOp{{
			Name: "gode",
			Entry: map[string]any{
				"type": "http",
				"url":  mcpURL,
			},
			MergeExisting: true,
			DeleteKeys:    []string{"command", "args", "env", "serverUrl"},
		}}, opts)
		return p, err
	case "codex":
		p := filepath.Join(home, ".codex", "config.toml")
		_, err := mcpconfig.PatchCodexTOMLFile(p, []mcpconfig.TOMLServerOp{{
			Name:      "gode",
			SetFields: map[string]any{"url": mcpURL},
			DelFields: []string{"command", "args", "type"},
		}}, opts)
		return p, err
	case "cursor":
		p := filepath.Join(home, ".cursor", "mcp.json")
		_, err := mcpconfig.PatchJSONMCPFile(p, []mcpconfig.JSONServerOp{{
			Name: "gode",
			Entry: map[string]any{
				"url": mcpURL,
			},
			MergeExisting: true,
			DeleteKeys:    []string{"command", "args", "env", "serverUrl", "type"},
		}}, opts)
		return p, err
	case "antigravity":
		primary := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		ops := []mcpconfig.JSONServerOp{{
			Name:          "gode",
			Entry:         map[string]any{"url": mcpURL},
			MergeExisting: true,
			DeleteKeys:    []string{"command", "args", "env", "serverUrl", "type"},
		}}
		_, primaryErr := mcpconfig.PatchJSONMCPFile(primary, ops, opts)

		// Also sync legacy Antigravity Desktop path when ~/.gemini/antigravity exists.
		var legacyErr error
		legacyDir := filepath.Join(home, ".gemini", "antigravity")
		if info, err := os.Stat(legacyDir); err == nil && info.IsDir() {
			legacyPath := filepath.Join(legacyDir, "mcp_config.json")
			if _, err := mcpconfig.PatchJSONMCPFile(legacyPath, ops, opts); err != nil {
				legacyErr = fmt.Errorf("sync legacy Antigravity config %s: %w", legacyPath, err)
			}
		} else if err != nil && !os.IsNotExist(err) {
			legacyErr = fmt.Errorf("inspect legacy Antigravity dir %s: %w", legacyDir, err)
		}

		if primaryErr != nil && legacyErr != nil {
			return primary, errors.Join(fmt.Errorf("update primary Antigravity config %s: %w", primary, primaryErr), legacyErr)
		}
		if primaryErr != nil {
			return primary, primaryErr
		}
		if legacyErr != nil {
			return primary, fmt.Errorf("updated %s (partial success), but failed to %w", primary, legacyErr)
		}
		return primary, nil
	default:
		return "", fmt.Errorf("unsupported MCP client %q", clientID)
	}
}

// UninstallMCPClient removes the `gode` MCP server entry from clientID while
// preserving all other settings, comments, and sibling servers.
func UninstallMCPClient(homeDir, clientID string) (string, error) {
	home := resolveHomeDir(homeDir)
	if home == "" {
		return "", fmt.Errorf("cannot locate user home directory")
	}

	opts := mcpconfig.PatchOptions{
		NewFilePerm:  0o600,
		AllowedRoots: []string{home},
	}
	switch strings.ToLower(strings.TrimSpace(clientID)) {
	case "claude":
		p := filepath.Join(home, ".claude.json")
		_, err := mcpconfig.PatchJSONMCPFile(p, []mcpconfig.JSONServerOp{{Name: "gode", Remove: true}}, opts)
		return p, err
	case "codex":
		p := filepath.Join(home, ".codex", "config.toml")
		_, err := mcpconfig.PatchCodexTOMLFile(p, []mcpconfig.TOMLServerOp{{Name: "gode", Remove: true}}, opts)
		return p, err
	case "cursor":
		p := filepath.Join(home, ".cursor", "mcp.json")
		_, err := mcpconfig.PatchJSONMCPFile(p, []mcpconfig.JSONServerOp{{Name: "gode", Remove: true}}, opts)
		return p, err
	case "antigravity":
		primary := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		ops := []mcpconfig.JSONServerOp{{Name: "gode", Remove: true}}
		_, primaryErr := mcpconfig.PatchJSONMCPFile(primary, ops, opts)

		var legacyErr error
		legacy := filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")
		if _, err := os.Stat(legacy); err == nil {
			if _, rerr := mcpconfig.PatchJSONMCPFile(legacy, ops, opts); rerr != nil {
				legacyErr = fmt.Errorf("remove legacy Antigravity config %s: %w", legacy, rerr)
			}
		} else if !os.IsNotExist(err) {
			legacyErr = fmt.Errorf("inspect legacy Antigravity config %s: %w", legacy, err)
		}

		if primaryErr != nil && legacyErr != nil {
			return primary, errors.Join(fmt.Errorf("remove primary Antigravity config %s: %w", primary, primaryErr), legacyErr)
		}
		if primaryErr != nil {
			return primary, primaryErr
		}
		if legacyErr != nil {
			return primary, fmt.Errorf("updated %s (partial success), but failed to %w", primary, legacyErr)
		}
		return primary, nil
	default:
		return "", fmt.Errorf("unsupported MCP client %q", clientID)
	}
}

func resolveHomeDir(homeDir string) string {
	if strings.TrimSpace(homeDir) != "" {
		return homeDir
	}
	h, _ := os.UserHomeDir()
	return h
}

func pathExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func detectJSONClient(home, id, name, cfgPath, probeDir, targetURL string) ClientStatus {
	st := ClientStatus{
		ID:            id,
		Name:          name,
		ConfigPath:    cfgPath,
		ClientPresent: pathExists(cfgPath) || pathExists(probeDir),
	}
	reg, detail := inspectJSONMCPServer(cfgPath)
	st.Registered = reg
	st.CurrentDetail = detail
	st.MatchesCurrent = reg && targetURL != "" && strings.EqualFold(strings.TrimSpace(detail), targetURL)
	return st
}

func detectAntigravityClient(home, targetURL string) ClientStatus {
	primary := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	legacy := filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")
	st := ClientStatus{
		ID:         "antigravity",
		Name:       "Antigravity",
		ConfigPath: primary,
		ClientPresent: pathExists(primary) ||
			pathExists(legacy) ||
			pathExists(filepath.Join(home, ".gemini", "antigravity")) ||
			pathExists(filepath.Join(home, ".gemini", "antigravity-cli")),
	}
	if reg, detail := inspectJSONMCPServer(primary); reg {
		st.Registered = true
		st.CurrentDetail = detail
		st.MatchesCurrent = targetURL != "" && strings.EqualFold(strings.TrimSpace(detail), targetURL)
		return st
	}
	if reg, detail := inspectJSONMCPServer(legacy); reg {
		st.Registered = true
		st.ConfigPath = legacy
		st.CurrentDetail = detail
		st.MatchesCurrent = targetURL != "" && strings.EqualFold(strings.TrimSpace(detail), targetURL)
	}
	return st
}

func inspectJSONMCPServer(cfgPath string) (registered bool, detail string) {
	data, err := os.ReadFile(cfgPath)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return false, ""
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return false, ""
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return false, ""
	}
	entry, ok := servers["gode"].(map[string]any)
	if !ok {
		return false, ""
	}
	if u, ok := entry["url"].(string); ok && strings.TrimSpace(u) != "" {
		return true, strings.TrimSpace(u)
	}
	if u, ok := entry["serverUrl"].(string); ok && strings.TrimSpace(u) != "" {
		return true, strings.TrimSpace(u)
	}
	if cmd, ok := entry["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return true, "stdio: " + filepath.Base(strings.TrimSpace(cmd))
	}
	return true, "configured"
}

func detectCodexClient(home, targetURL string) ClientStatus {
	cfgPath := filepath.Join(home, ".codex", "config.toml")
	st := ClientStatus{
		ID:            "codex",
		Name:          "Codex",
		ConfigPath:    cfgPath,
		ClientPresent: pathExists(cfgPath) || pathExists(filepath.Join(home, ".codex")),
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return st
	}
	reg, detail := inspectCodexTOMLServer(string(data))
	st.Registered = reg
	st.CurrentDetail = detail
	st.MatchesCurrent = reg && targetURL != "" && strings.EqualFold(strings.TrimSpace(detail), targetURL)
	return st
}

func inspectCodexTOMLServer(content string) (registered bool, detail string) {
	if strings.TrimSpace(content) == "" {
		return false, ""
	}
	var doc map[string]any
	if err := toml.Unmarshal([]byte(content), &doc); err != nil {
		return false, ""
	}
	servers, ok := doc["mcp_servers"].(map[string]any)
	if !ok {
		return false, ""
	}
	entry, ok := servers["gode"].(map[string]any)
	if !ok {
		return false, ""
	}
	if u, ok := entry["url"].(string); ok && strings.TrimSpace(u) != "" {
		return true, strings.TrimSpace(u)
	}
	if cmd, ok := entry["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return true, "stdio: " + filepath.Base(strings.TrimSpace(cmd))
	}
	return true, "configured"
}
