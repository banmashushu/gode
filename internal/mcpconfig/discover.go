package mcpconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// DiscoverLocalConfigs performs a pure static, read-only scan of local external
// AI client MCP configurations (Claude user/local/project, Codex user, Cursor user,
// and Antigravity primary/legacy). It executes zero subprocesses.
//
// It filters Claude local configs and disabledMcpServers strictly to projectRoot,
// resolves local > project > user precedence per (clientID, rawName), and
// quarantines any pre-existing external "gode" entry with ReservedConflict=true.
func DiscoverLocalConfigs(homeDir, projectRoot string) ([]DiscoveredNode, []error) {
	home := resolveHomeDir(homeDir)
	proj := cleanOrEmpty(projectRoot)

	var (
		nodes          []DiscoveredNode
		errs           []error
		claudeDisabled = map[string]bool{}
	)

	// 1. Claude ~/.claude.json (user mcpServers + projects[projectRoot].mcpServers & disabledMcpServers).
	if home != "" {
		claudePath := filepath.Join(home, ".claude.json")
		cNodes, disabled, err := scanClaudeJSON(claudePath, proj)
		if err != nil {
			errs = append(errs, err)
		}
		nodes = append(nodes, cNodes...)
		for name := range disabled {
			claudeDisabled[name] = true
		}
	}

	// 2. Claude project <projectRoot>/.mcp.json (reject untrusted symlinks during read-only discovery too).
	if proj != "" {
		projPath := filepath.Join(proj, ".mcp.json")
		if err := rejectIfSymlink(projPath); err != nil {
			errs = append(errs, err)
		} else {
			pNodes, err := scanStandardJSONMCPFile(projPath, TargetClaudeProject, "claude", ScopeProject, proj, proj, 0)
			if err != nil {
				errs = append(errs, err)
			}
			nodes = append(nodes, pNodes...)
		}
	}

	// Apply Claude project disabledMcpServers across all Claude scopes for this workspace.
	if len(claudeDisabled) > 0 {
		for i := range nodes {
			if nodes[i].ClientID == "claude" && claudeDisabled[nodes[i].RawName] {
				nodes[i].DisabledInProject = true
			}
		}
	}

	// 3. Codex ~/.codex/config.toml.
	if home != "" {
		codexPath := filepath.Join(home, ".codex", "config.toml")
		xNodes, err := scanCodexTOML(codexPath)
		if err != nil {
			errs = append(errs, err)
		}
		nodes = append(nodes, xNodes...)
	}

	// 4. Cursor ~/.cursor/mcp.json.
	if home != "" {
		cursorPath := filepath.Join(home, ".cursor", "mcp.json")
		cuNodes, err := scanStandardJSONMCPFile(cursorPath, TargetCursorUser, "cursor", ScopeUser, "", "", 0)
		if err != nil {
			errs = append(errs, err)
		}
		nodes = append(nodes, cuNodes...)
	}

	// 5. Antigravity primary (~/.gemini/config/mcp_config.json) & legacy (~/.gemini/antigravity/mcp_config.json).
	if home != "" {
		agyPrimary := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		agyLegacy := filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")
		pNodes, err := scanStandardJSONMCPFile(agyPrimary, TargetAntigravityUser, "antigravity", ScopeUser, "", "", 2)
		if err != nil {
			errs = append(errs, err)
		}
		nodes = append(nodes, pNodes...)

		// Only scan legacy if it resolves to a different physical file than primary.
		resPrimary, _ := resolvePathWithSymlinks(agyPrimary)
		resLegacy, _ := resolvePathWithSymlinks(agyLegacy)
		if resLegacy != resPrimary {
			lNodes, err := scanStandardJSONMCPFile(agyLegacy, TargetAntigravityUser, "antigravity", ScopeUser, "", "", 1)
			if err != nil {
				errs = append(errs, err)
			}
			nodes = append(nodes, lNodes...)
		}
	}

	// Resolve precedence & quarantine external "gode".
	resolveDiscoveryPrecedence(nodes, home)

	// Deterministic output ordering.
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].ClientID != nodes[j].ClientID {
			return nodes[i].ClientID < nodes[j].ClientID
		}
		ri, rj := scopeRank(nodes[i].Scope), scopeRank(nodes[j].Scope)
		if ri != rj {
			return ri > rj
		}
		if nodes[i].RawName != nodes[j].RawName {
			return nodes[i].RawName < nodes[j].RawName
		}
		return nodes[i].ConfigPath < nodes[j].ConfigPath
	})

	return nodes, errs
}

func scanClaudeJSON(cfgPath, projectRoot string) ([]DiscoveredNode, map[string]bool, error) {
	ver, data, ok, err := readOptionalConfigFile(cfgPath)
	if err != nil || !ok {
		return nil, nil, err
	}
	root, err := decodeLenientJSONObject(data)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", cfgPath, err)
	}
	resolvedPath, _ := resolvePathWithSymlinks(cfgPath)
	if resolvedPath == "" {
		resolvedPath = filepath.Clean(cfgPath)
	}

	var nodes []DiscoveredNode
	// User-scoped top-level mcpServers.
	if rawServers, ok := root["mcpServers"].(map[string]any); ok {
		for _, name := range sortedAnyMapKeys(rawServers) {
			entry, ok := rawServers[name].(map[string]any)
			if !ok {
				continue
			}
			spec := parseJSONServerSpec(name, entry)
			nodes = append(nodes, buildDiscoveredNode(
				TargetClaudeUser, "claude", ScopeUser,
				resolvedPath, "", "", name, spec, entry, false, ver.SHA256,
			))
		}
	}

	// Project-local mcpServers & disabledMcpServers under projects[projectRoot].
	disabled := map[string]bool{}
	if projectRoot != "" {
		if projects, ok := root["projects"].(map[string]any); ok {
			projObj := matchClaudeProjectEntry(projects, projectRoot)
			if projObj != nil {
				if rawDisabled, ok := projObj["disabledMcpServers"].([]any); ok {
					for _, item := range rawDisabled {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							disabled[s] = true
						}
					}
				}
				if rawLocalServers, ok := projObj["mcpServers"].(map[string]any); ok {
					for _, name := range sortedAnyMapKeys(rawLocalServers) {
						entry, ok := rawLocalServers[name].(map[string]any)
						if !ok {
							continue
						}
						spec := parseJSONServerSpec(name, entry)
						nodes = append(nodes, buildDiscoveredNode(
							TargetClaudeLocal, "claude", ScopeLocal,
							resolvedPath, projectRoot, projectRoot, name, spec, entry, false, ver.SHA256,
						))
					}
				}
			}
		}
	}

	return nodes, disabled, nil
}

func matchClaudeProjectEntry(projects map[string]any, projectRoot string) map[string]any {
	cleanProj := filepath.Clean(projectRoot)
	resProj, _ := resolvePathWithSymlinks(cleanProj)

	// Exact cleaned match first.
	for k, v := range projects {
		if filepath.Clean(k) == cleanProj {
			if m, ok := v.(map[string]any); ok {
				return m
			}
		}
	}
	// Symlink-resolved fallback match (e.g. /var vs /private/var on macOS).
	if resProj != "" {
		for k, v := range projects {
			rk, _ := resolvePathWithSymlinks(filepath.Clean(k))
			if rk != "" && rk == resProj {
				if m, ok := v.(map[string]any); ok {
					return m
				}
			}
		}
	}
	return nil
}

func scanStandardJSONMCPFile(
	cfgPath string,
	targetID TargetID,
	clientID string,
	scope Scope,
	projectRoot string,
	execCwd string,
	_ int,
) ([]DiscoveredNode, error) {
	ver, data, ok, err := readOptionalConfigFile(cfgPath)
	if err != nil || !ok {
		return nil, err
	}
	root, err := decodeLenientJSONObject(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", cfgPath, err)
	}
	resolvedPath, _ := resolvePathWithSymlinks(cfgPath)
	if resolvedPath == "" {
		resolvedPath = filepath.Clean(cfgPath)
	}

	rawServers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return nil, nil
	}
	var nodes []DiscoveredNode
	for _, name := range sortedAnyMapKeys(rawServers) {
		entry, ok := rawServers[name].(map[string]any)
		if !ok {
			continue
		}
		spec := parseJSONServerSpec(name, entry)
		nodes = append(nodes, buildDiscoveredNode(
			targetID, clientID, scope,
			resolvedPath, projectRoot, execCwd, name, spec, entry, false, ver.SHA256,
		))
	}
	return nodes, nil
}

func scanCodexTOML(cfgPath string) ([]DiscoveredNode, error) {
	ver, data, ok, err := readOptionalConfigFile(cfgPath)
	if err != nil || !ok {
		return nil, err
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", cfgPath, err)
	}
	resolvedPath, _ := resolvePathWithSymlinks(cfgPath)
	if resolvedPath == "" {
		resolvedPath = filepath.Clean(cfgPath)
	}

	rawServers, ok := doc["mcp_servers"].(map[string]any)
	if !ok {
		return nil, nil
	}
	var nodes []DiscoveredNode
	for _, name := range sortedAnyMapKeys(rawServers) {
		entry, ok := rawServers[name].(map[string]any)
		if !ok {
			continue
		}
		spec, disabled, cwd := parseCodexTOMLServerSpec(name, entry)
		nodes = append(nodes, buildDiscoveredNode(
			TargetCodexUser, "codex", ScopeUser,
			resolvedPath, "", cwd, name, spec, entry, disabled, ver.SHA256,
		))
	}
	return nodes, nil
}

func buildDiscoveredNode(
	targetID TargetID,
	clientID string,
	scope Scope,
	resolvedPath string,
	projectRoot string,
	execCwd string,
	rawName string,
	spec ServerSpec,
	rawEntry map[string]any,
	disabled bool,
	fileHash string,
) DiscoveredNode {
	isGodeName := strings.EqualFold(strings.TrimSpace(rawName), "gode")
	managedByGode := isGodeName && IsGodeOwnGatewaySpec(spec)
	reserved := isGodeName && !managedByGode
	rawNodeDigest, _ := ComputeRawNodeDigest(rawEntry)
	return DiscoveredNode{
		UID:                  BuildNodeUID(clientID, scope, resolvedPath, projectRoot, rawName),
		TargetID:             targetID,
		ClientID:             clientID,
		Scope:                scope,
		ConfigPath:           resolvedPath,
		ProjectRoot:          projectRoot,
		ExecCwd:              execCwd,
		RawName:              rawName,
		ServerSpec:           spec,
		Disabled:             disabled,
		ManagedByGodeGateway: managedByGode,
		ReservedConflict:     reserved,
		ConfigDigest:         ComputeConfigDigest(spec),
		CredentialDigest:     ComputeCredentialDigest(spec),
		RawNodeDigest:        rawNodeDigest,
		FileHash:             fileHash,
	}
}

func resolveDiscoveryPrecedence(nodes []DiscoveredNode, home string) {
	agyLegacyResolved := ""
	if home != "" {
		agyLegacyResolved, _ = resolvePathWithSymlinks(filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"))
	}

	type groupKey struct {
		clientID string
		rawName  string
	}
	groups := map[groupKey][]int{}
	for i := range nodes {
		if nodes[i].ReservedConflict {
			nodes[i].Effective = false
			nodes[i].ShadowedBy = "reserved:gode"
			continue
		}
		gk := groupKey{clientID: nodes[i].ClientID, rawName: nodes[i].RawName}
		groups[gk] = append(groups[gk], i)
	}

	for _, idxs := range groups {
		// Pick highest precedence: local (3) > project (2) > user (1);
		// tie-breaker for Antigravity: primary config wins over legacy config.
		winner := idxs[0]
		for _, idx := range idxs[1:] {
			if nodePrecedenceScore(nodes[idx], agyLegacyResolved) > nodePrecedenceScore(nodes[winner], agyLegacyResolved) {
				winner = idx
			}
		}
		nodes[winner].Effective = true
		nodes[winner].ShadowedBy = ""
		for _, idx := range idxs {
			if idx == winner {
				continue
			}
			nodes[idx].Effective = false
			nodes[idx].ShadowedBy = nodes[winner].UID
		}
	}
}

func scopeRank(s Scope) int {
	switch s {
	case ScopeLocal:
		return 3
	case ScopeProject:
		return 2
	case ScopeUser:
		return 1
	default:
		return 0
	}
}

func nodePrecedenceScore(n DiscoveredNode, agyLegacyResolved string) int {
	score := scopeRank(n.Scope) * 10
	if n.ClientID == "antigravity" && agyLegacyResolved != "" && filepath.Clean(n.ConfigPath) != filepath.Clean(agyLegacyResolved) {
		score += 5
	}
	return score
}

func readOptionalConfigFile(path string) (FileVersion, []byte, bool, error) {
	ver, data, err := readFileVersionAndBytes(path)
	if err != nil {
		return FileVersion{}, nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if !ver.Exists || len(bytes.TrimSpace(data)) == 0 {
		return ver, nil, false, nil
	}
	return ver, data, true, nil
}

// decodeLenientJSONObject parses a JSON config file for read-only discovery using UseNumber().
func decodeLenientJSONObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	if root == nil {
		return nil, fmt.Errorf("JSON root is not an object")
	}
	return root, nil
}

func parseJSONServerSpec(name string, entry map[string]any) ServerSpec {
	spec := ServerSpec{
		Name: name,
	}
	rawType := strings.ToLower(strings.TrimSpace(stringField(entry, "type")))
	rawURL := strings.TrimSpace(stringField(entry, "url"))
	if rawURL == "" {
		rawURL = strings.TrimSpace(stringField(entry, "serverUrl"))
	}
	cmd := strings.TrimSpace(stringField(entry, "command"))

	switch {
	case rawType == "sse":
		spec.Transport = TransportSSE
		spec.URL = rawURL
	case rawType == "http" || rawType == "streamable-http" || rawType == "streamable_http":
		spec.Transport = TransportHTTP
		spec.URL = rawURL
	case rawType == "stdio":
		spec.Transport = TransportStdio
		spec.Command = cmd
	case rawURL != "":
		spec.URL = rawURL
		if looksLikeSSEURL(rawURL) {
			spec.Transport = TransportSSE
		} else {
			spec.Transport = TransportHTTP
		}
	case cmd != "":
		spec.Transport = TransportStdio
		spec.Command = cmd
	default:
		spec.Transport = TransportHTTP
	}

	if hdrs := stringMapField(entry, "headers"); len(hdrs) > 0 {
		spec.Headers = hdrs
	}
	if args := stringSliceField(entry, "args"); len(args) > 0 {
		spec.Args = args
	}
	if env := stringMapField(entry, "env"); len(env) > 0 {
		spec.Env = env
	}
	spec.AuthMode = inferAuthMode(spec)
	return spec
}

func parseCodexTOMLServerSpec(name string, entry map[string]any) (ServerSpec, bool, string) {
	spec := ServerSpec{
		Name: name,
	}
	rawURL := strings.TrimSpace(stringField(entry, "url"))
	cmd := strings.TrimSpace(stringField(entry, "command"))
	rawType := strings.ToLower(strings.TrimSpace(stringField(entry, "type")))
	cwd := strings.TrimSpace(stringField(entry, "cwd"))

	disabled := false
	if en, ok := entry["enabled"].(bool); ok && !en {
		disabled = true
	}

	switch {
	case rawType == "sse":
		spec.Transport = TransportSSE
		spec.URL = rawURL
	case rawURL != "":
		spec.URL = rawURL
		if looksLikeSSEURL(rawURL) {
			spec.Transport = TransportSSE
		} else {
			spec.Transport = TransportHTTP
		}
	case cmd != "":
		spec.Transport = TransportStdio
		spec.Command = cmd
	default:
		spec.Transport = TransportHTTP
	}

	if args := stringSliceField(entry, "args"); len(args) > 0 {
		spec.Args = args
	}
	if env := stringMapField(entry, "env"); len(env) > 0 {
		spec.Env = env
	}

	headers := map[string]string{}
	if bearerVar := strings.TrimSpace(stringField(entry, "bearer_token_env_var")); bearerVar != "" {
		headers["Authorization"] = fmt.Sprintf("Bearer ${%s}", bearerVar)
	}
	for k, envVar := range stringMapField(entry, "env_http_headers") {
		if strings.TrimSpace(envVar) != "" {
			headers[k] = fmt.Sprintf("${%s}", strings.TrimSpace(envVar))
		}
	}
	for k, v := range stringMapField(entry, "http_headers") {
		headers[k] = v
	}
	if len(headers) > 0 {
		spec.Headers = headers
	}
	spec.AuthMode = inferAuthMode(spec)
	return spec, disabled, cwd
}

func looksLikeSSEURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.HasSuffix(strings.ToLower(raw), "/sse")
	}
	p := strings.ToLower(strings.TrimRight(u.Path, "/"))
	return strings.HasSuffix(p, "/sse")
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func stringSliceField(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	raw, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return append([]string(nil), ss...)
		}
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func stringMapField(m map[string]any, key string) map[string]string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	raw, ok := v.(map[string]any)
	if !ok {
		if sm, ok := v.(map[string]string); ok {
			cp := make(map[string]string, len(sm))
			for k, val := range sm {
				cp[k] = val
			}
			return cp
		}
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, item := range raw {
		if s, ok := item.(string); ok {
			out[k] = s
		}
	}
	return out
}

func sortedAnyMapKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
