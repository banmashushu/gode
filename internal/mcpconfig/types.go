package mcpconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// TargetID identifies a concrete external AI client configuration target.
type TargetID string

const (
	TargetClaudeUser      TargetID = "claude-user"
	TargetClaudeLocal     TargetID = "claude-local"
	TargetClaudeProject   TargetID = "claude-project"
	TargetCodexUser       TargetID = "codex-user"
	TargetCursorUser      TargetID = "cursor-user"
	TargetAntigravityUser TargetID = "antigravity-user"
)

// Transport identifies how an MCP server is contacted.
type Transport string

const (
	TransportHTTP  Transport = "http"
	TransportSSE   Transport = "sse"
	TransportStdio Transport = "stdio"
)

// AuthMode describes how an external MCP server authenticates.
type AuthMode string

const (
	AuthNone   AuthMode = "none"
	AuthOAuth  AuthMode = "oauth"
	AuthHeader AuthMode = "header"
	AuthEnvRef AuthMode = "envref"
)

// Scope describes the precedence scope of a local MCP configuration node.
type Scope string

const (
	ScopeLocal   Scope = "local"
	ScopeProject Scope = "project"
	ScopeUser    Scope = "user"
	ScopeDynamic Scope = "dynamic"
)

// TargetMeta describes a physical configuration target for an external AI client.
type TargetMeta struct {
	ID               TargetID `json:"id"`
	ClientID         string   `json:"client_id"`
	DisplayName      string   `json:"display_name"`
	Scope            Scope    `json:"scope"`
	Format           string   `json:"format"` // "json" or "toml"
	ConfigPath       string   `json:"config_path"`
	LegacyConfigPath string   `json:"legacy_config_path,omitempty"`
	AllowedRoots     []string `json:"allowed_roots,omitempty"`
	ProjectScoped    bool     `json:"project_scoped"`
	GlobalTarget     bool     `json:"global_target"`
	Available        bool     `json:"available"`
}

// TargetSupportsTransport reports whether targetID supports the given MCP transport.
func TargetSupportsTransport(targetID TargetID, transport Transport) bool {
	t := Transport(strings.ToLower(strings.TrimSpace(string(transport))))
	if targetID == TargetCodexUser && t == TransportSSE {
		return false
	}
	switch t {
	case TransportHTTP, TransportSSE, TransportStdio:
		return true
	default:
		return false
	}
}

// AllTargets returns metadata for all supported MCP configuration targets
// resolved against homeDir (defaulting to os.UserHomeDir) and projectRoot.
func AllTargets(homeDir, projectRoot string) []TargetMeta {
	home := resolveHomeDir(homeDir)
	proj := strings.TrimSpace(projectRoot)
	if proj != "" {
		proj = filepath.Clean(proj)
	}

	userAvail := home != ""
	projAvail := proj != ""

	claudeUserPath := ""
	codexUserPath := ""
	cursorUserPath := ""
	agyUserPath := ""
	agyLegacyPath := ""
	var userRoots, projRoots []string
	if userAvail {
		claudeUserPath = filepath.Join(home, ".claude.json")
		codexUserPath = filepath.Join(home, ".codex", "config.toml")
		cursorUserPath = filepath.Join(home, ".cursor", "mcp.json")
		agyUserPath = filepath.Join(home, ".gemini", "config", "mcp_config.json")
		agyLegacyPath = filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")
		userRoots = []string{home}
	}

	claudeProjPath := ""
	if projAvail {
		claudeProjPath = filepath.Join(proj, ".mcp.json")
		projRoots = []string{proj}
	}

	return []TargetMeta{
		{
			ID:           TargetClaudeUser,
			ClientID:     "claude",
			DisplayName:  "Claude Code (User)",
			Scope:        ScopeUser,
			Format:       "json",
			ConfigPath:   claudeUserPath,
			AllowedRoots: append([]string(nil), userRoots...),
			GlobalTarget: true,
			Available:    userAvail,
		},
		{
			ID:            TargetClaudeProject,
			ClientID:      "claude",
			DisplayName:   "Claude Code (Project .mcp.json)",
			Scope:         ScopeProject,
			Format:        "json",
			ConfigPath:    claudeProjPath,
			AllowedRoots:  append([]string(nil), projRoots...),
			ProjectScoped: true,
			GlobalTarget:  false,
			Available:     projAvail,
		},
		{
			ID:           TargetCodexUser,
			ClientID:     "codex",
			DisplayName:  "Codex (User)",
			Scope:        ScopeUser,
			Format:       "toml",
			ConfigPath:   codexUserPath,
			AllowedRoots: append([]string(nil), userRoots...),
			GlobalTarget: true,
			Available:    userAvail,
		},
		{
			ID:           TargetCursorUser,
			ClientID:     "cursor",
			DisplayName:  "Cursor (User)",
			Scope:        ScopeUser,
			Format:       "json",
			ConfigPath:   cursorUserPath,
			AllowedRoots: append([]string(nil), userRoots...),
			GlobalTarget: true,
			Available:    userAvail,
		},
		{
			ID:               TargetAntigravityUser,
			ClientID:         "antigravity",
			DisplayName:      "Antigravity (User)",
			Scope:            ScopeUser,
			Format:           "json",
			ConfigPath:       agyUserPath,
			LegacyConfigPath: agyLegacyPath,
			AllowedRoots:     append([]string(nil), userRoots...),
			GlobalTarget:     true,
			Available:        userAvail,
		},
	}
}

// LookupTarget returns the TargetMeta for id resolved against homeDir and projectRoot.
func LookupTarget(id TargetID, homeDir, projectRoot string) (TargetMeta, bool) {
	for _, t := range AllTargets(homeDir, projectRoot) {
		if t.ID == id {
			return t, true
		}
	}
	return TargetMeta{}, false
}

// ServerSpec describes the transport, endpoint/command, and auth settings of an MCP server.
type ServerSpec struct {
	Name      string            `json:"name"`
	Transport Transport         `json:"transport"`
	URL       string            `json:"url,omitempty"`
	AuthMode  AuthMode          `json:"auth_mode,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// Clone returns a deep copy of ServerSpec.
func (s ServerSpec) Clone() ServerSpec {
	out := s
	if s.Headers != nil {
		out.Headers = make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			out.Headers[k] = v
		}
	}
	if s.Args != nil {
		out.Args = make([]string, len(s.Args))
		copy(out.Args, s.Args)
	}
	if s.Env != nil {
		out.Env = make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			out.Env[k] = v
		}
	}
	return out
}

// Normalized returns a copy with normalized whitespace on scalar identifiers
// (preserving exact Args entries including spaces and empty strings) and
// clearing Headers when AuthMode is explicitly AuthNone.
func (s ServerSpec) Normalized() ServerSpec {
	out := s.Clone()
	out.Name = strings.TrimSpace(out.Name)
	out.URL = strings.TrimSpace(out.URL)
	out.Command = strings.TrimSpace(out.Command)
	out.Transport = Transport(strings.ToLower(strings.TrimSpace(string(out.Transport))))
	out.AuthMode = AuthMode(strings.ToLower(strings.TrimSpace(string(out.AuthMode))))
	if out.AuthMode == "" {
		out.AuthMode = inferAuthMode(out)
	}
	if out.AuthMode == AuthNone {
		out.Headers = nil
	}
	return out
}

func inferAuthMode(s ServerSpec) AuthMode {
	if len(s.Headers) == 0 {
		return AuthNone
	}
	allVar := true
	for _, v := range s.Headers {
		if !IsPureHeaderVarRef(v) {
			allVar = false
			break
		}
	}
	if allVar {
		return AuthEnvRef
	}
	return AuthHeader
}

// ValidateServerSpec validates a ServerSpec for serialization and distribution.
func ValidateServerSpec(spec ServerSpec) error {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return fmt.Errorf("server name is empty")
	}
	if name != spec.Name {
		return fmt.Errorf("server name %q must not have leading or trailing whitespace", spec.Name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return fmt.Errorf("server name %q contains invalid character", name)
		}
	}

	switch spec.Transport {
	case TransportHTTP, TransportSSE:
		rawURL := strings.TrimSpace(spec.URL)
		if rawURL == "" {
			return fmt.Errorf("server %q: URL is required for %s transport", name, spec.Transport)
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			if ue, ok := err.(*url.Error); ok && ue.Err != nil {
				return fmt.Errorf("server %q: invalid URL: %v", name, ue.Err)
			}
			return fmt.Errorf("server %q: invalid URL", name)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("server %q: URL scheme must be http or https", name)
		}
		if strings.TrimSpace(u.Host) == "" {
			return fmt.Errorf("server %q: URL must include a host", name)
		}
	case TransportStdio:
		if strings.TrimSpace(spec.Command) == "" {
			return fmt.Errorf("server %q: command is required for stdio transport", name)
		}
	default:
		return fmt.Errorf("server %q: unsupported transport %q", name, spec.Transport)
	}

	for k, v := range spec.Headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n\x00:") {
			return fmt.Errorf("server %q: invalid header key %q", name, k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("server %q: header %q contains illegal control characters", name, k)
		}
	}
	for k, v := range spec.Env {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "=\r\n\x00") {
			return fmt.Errorf("server %q: invalid env key %q", name, k)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("server %q: env %q contains NUL byte", name, k)
		}
	}
	return nil
}

// ValidateEnvPairs validates raw KEY/VALUE entries and rejects duplicate keys.
func ValidateEnvPairs(pairs [][2]string) (map[string]string, error) {
	out := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		k := strings.TrimSpace(pair[0])
		if k == "" || strings.ContainsAny(k, "=\r\n\x00") {
			return nil, fmt.Errorf("invalid env key %q", pair[0])
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("duplicate env key %q", k)
		}
		if strings.ContainsRune(pair[1], 0) {
			return nil, fmt.Errorf("env %q contains NUL byte", k)
		}
		out[k] = pair[1]
	}
	return out, nil
}

// Provenance records where a managed server was originally copied from.
type Provenance struct {
	FromScope      Scope  `json:"from_scope"`
	SourceFile     string `json:"source_file"`
	ProjectRoot    string `json:"project_root,omitempty"`
	ExecCwd        string `json:"exec_cwd,omitempty"`
	ContentVersion string `json:"content_version,omitempty"`
}

// Clone returns a deep copy of Provenance.
func (p *Provenance) Clone() *Provenance {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// ManagedServer represents a server entry stored in Gode's managed MCP catalog.
type ManagedServer struct {
	ID          string      `json:"id"`
	ManagedRev  int64       `json:"managed_rev"`
	OriginLabel string      `json:"origin_label,omitempty"`
	Provenance  *Provenance `json:"provenance,omitempty"`
	ServerSpec
}

// Clone returns a deep copy of ManagedServer.
func (m ManagedServer) Clone() ManagedServer {
	out := m
	out.Provenance = m.Provenance.Clone()
	out.ServerSpec = m.ServerSpec.Clone()
	return out
}

// DiscoveredNode represents one physical MCP server record found by static config scanning.
type DiscoveredNode struct {
	UID         string   `json:"uid"`
	TargetID    TargetID `json:"target_id"`
	ClientID    string   `json:"client_id"`
	Scope       Scope    `json:"scope"`
	ConfigPath  string   `json:"config_path"`
	ProjectRoot string   `json:"project_root,omitempty"`
	ExecCwd     string   `json:"exec_cwd,omitempty"`
	RawName     string   `json:"raw_name"`
	ServerSpec
	DisabledInProject    bool   `json:"disabled_in_project,omitempty"`
	Disabled             bool   `json:"disabled,omitempty"`
	ManagedByGodeGateway bool   `json:"managed_by_gode_gateway,omitempty"`
	ReservedConflict     bool   `json:"reserved_conflict,omitempty"`
	Effective            bool   `json:"effective"`
	ShadowedBy           string `json:"shadowed_by,omitempty"`
	ConfigDigest         string `json:"config_digest"`
	CredentialDigest     string `json:"credential_digest"`
	RawNodeDigest        string `json:"raw_node_digest,omitempty"`
	FileHash             string `json:"file_hash"`
}

// BuildNodeUID builds a deterministic physical node key from
// (client, scope, resolvedPath, projectRoot, rawName).
func BuildNodeUID(clientID string, scope Scope, resolvedPath, projectRoot, rawName string) string {
	h := sha256.New()
	writeLenPrefixed(h, strings.ToLower(strings.TrimSpace(clientID)))
	writeLenPrefixed(h, string(scope))
	writeLenPrefixed(h, filepath.Clean(resolvedPath))
	writeLenPrefixed(h, cleanOrEmpty(projectRoot))
	writeLenPrefixed(h, rawName)
	sum := hex.EncodeToString(h.Sum(nil))
	return fmt.Sprintf("%s:%s:%s:%s", strings.ToLower(strings.TrimSpace(clientID)), scope, rawName, sum[:12])
}

// ComputeConfigDigest computes a canonical SHA-256 hex-prefix digest over the
// non-secret, target-persistable structural configuration of spec (excluding
// managed-only metadata like AuthMode so OAuth servers match after sync).
// It never embeds plaintext secrets in the returned digest string.
func ComputeConfigDigest(spec ServerSpec) string {
	masked := MaskSpecForDisplay(spec)
	h := sha256.New()
	writeLenPrefixed(h, "cfg-v2")
	writeLenPrefixed(h, strings.TrimSpace(spec.Name))
	writeLenPrefixed(h, strings.ToLower(strings.TrimSpace(string(spec.Transport))))
	writeLenPrefixed(h, canonicalMaskedURL(masked.URL))

	// Include sorted header keys (lowercased, not secret values).
	type hdrPair struct {
		lower string
		val   string
	}
	hPairs := make([]hdrPair, 0, len(spec.Headers))
	for k, v := range spec.Headers {
		hPairs = append(hPairs, hdrPair{lower: strings.ToLower(k), val: v})
	}
	sort.Slice(hPairs, func(i, j int) bool {
		if hPairs[i].lower != hPairs[j].lower {
			return hPairs[i].lower < hPairs[j].lower
		}
		return hPairs[i].val < hPairs[j].val
	})
	writeLenPrefixed(h, fmt.Sprintf("headers:%d", len(hPairs)))
	for _, hp := range hPairs {
		writeLenPrefixed(h, hp.lower)
		if IsPureHeaderVarRef(hp.val) {
			writeLenPrefixed(h, strings.TrimSpace(hp.val))
		} else {
			writeLenPrefixed(h, "<secret>")
		}
	}

	writeLenPrefixed(h, strings.TrimSpace(spec.Command))
	writeLenPrefixed(h, fmt.Sprintf("args:%d", len(masked.Args)))
	for _, a := range masked.Args {
		writeLenPrefixed(h, a)
	}

	// Include sorted env keys and non-secret values only.
	eKeys := sortedMapKeys(spec.Env)
	writeLenPrefixed(h, fmt.Sprintf("env:%d", len(eKeys)))
	for _, k := range eKeys {
		writeLenPrefixed(h, k)
		v := spec.Env[k]
		if IsSensitiveEnvKey(k) || valueLooksSecret(v) {
			if IsPureEnvVar(v) {
				writeLenPrefixed(h, v)
			} else {
				writeLenPrefixed(h, "<secret>")
			}
		} else {
			writeLenPrefixed(h, v)
		}
	}

	return "cfg:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// ComputeCredentialDigest computes a canonical SHA-256 hex-prefix digest over
// credential-bearing fields of spec (sorted keys). Plaintext secrets are hashed
// and never embedded in the returned digest string.
func ComputeCredentialDigest(spec ServerSpec) string {
	h := sha256.New()
	writeLenPrefixed(h, "cred-v1")
	hasCred := false

	// 1. URL userinfo & sensitive query params (sorted).
	if rawURL := strings.TrimSpace(spec.URL); rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil {
			if u.User != nil {
				hasCred = true
				writeLenPrefixed(h, "url.user")
				writeLenPrefixed(h, u.User.String())
			}
			q := u.Query()
			qKeys := sortedQueryKeys(q)
			for _, k := range qKeys {
				if !isSensitiveQueryParam(k) {
					continue
				}
				vals := append([]string(nil), q[k]...)
				sort.Strings(vals)
				for _, v := range vals {
					hasCred = true
					writeLenPrefixed(h, "url.q."+strings.ToLower(k))
					writeLenPrefixed(h, v)
				}
			}
		}
	}

	// 2. All headers (sorted).
	hKeys := sortedMapKeys(spec.Headers)
	for _, k := range hKeys {
		hasCred = true
		writeLenPrefixed(h, "hdr."+strings.ToLower(k))
		writeLenPrefixed(h, spec.Headers[k])
	}

	// 3. Credential-bearing args.
	maskedArgs := MaskArgs(spec.Args)
	for i := range spec.Args {
		if maskedArgs[i] != spec.Args[i] {
			hasCred = true
			writeLenPrefixed(h, fmt.Sprintf("arg.%d", i))
			writeLenPrefixed(h, spec.Args[i])
		}
	}

	// 4. Sensitive env entries (sorted).
	eKeys := sortedMapKeys(spec.Env)
	for _, k := range eKeys {
		v := spec.Env[k]
		if IsSensitiveEnvKey(k) || valueLooksSecret(v) {
			hasCred = true
			writeLenPrefixed(h, "env."+k)
			writeLenPrefixed(h, v)
		}
	}

	if !hasCred {
		return "cred:none"
	}
	return "cred:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// ComputeRawNodeDigest computes a canonical SHA-256 digest over an entire decoded
// JSON object or TOML server subtree (including client-only fields like enabled, cwd,
// timeouts, and arbitrary nested tables/arrays), preserving value types and array order
// while excluding comments, whitespace, and sibling servers (F1).
// Never embeds raw values in the returned digest string.
func ComputeRawNodeDigest(entry map[string]any) (string, error) {
	if entry == nil {
		return "", fmt.Errorf("raw node entry is nil")
	}
	h := sha256.New()
	writeLenPrefixed(h, "raw-node-v1")
	if err := hashCanonicalRawValue(h, entry); err != nil {
		return "", err
	}
	return "raw:" + hex.EncodeToString(h.Sum(nil)), nil
}

func hashCanonicalRawValue(w interface{ Write([]byte) (int, error) }, v any) error {
	switch x := v.(type) {
	case nil:
		writeLenPrefixed(w, "nil")
		return nil
	case bool:
		writeLenPrefixed(w, "bool")
		if x {
			writeLenPrefixed(w, "1")
		} else {
			writeLenPrefixed(w, "0")
		}
		return nil
	case string:
		writeLenPrefixed(w, "str")
		writeLenPrefixed(w, x)
		return nil
	case json.Number:
		writeLenPrefixed(w, "jnum")
		writeLenPrefixed(w, x.String())
		return nil
	case int:
		writeLenPrefixed(w, "int")
		writeLenPrefixed(w, strconv.FormatInt(int64(x), 10))
		return nil
	case int8:
		writeLenPrefixed(w, "int")
		writeLenPrefixed(w, strconv.FormatInt(int64(x), 10))
		return nil
	case int16:
		writeLenPrefixed(w, "int")
		writeLenPrefixed(w, strconv.FormatInt(int64(x), 10))
		return nil
	case int32:
		writeLenPrefixed(w, "int")
		writeLenPrefixed(w, strconv.FormatInt(int64(x), 10))
		return nil
	case int64:
		writeLenPrefixed(w, "int")
		writeLenPrefixed(w, strconv.FormatInt(x, 10))
		return nil
	case uint:
		writeLenPrefixed(w, "uint")
		writeLenPrefixed(w, strconv.FormatUint(uint64(x), 10))
		return nil
	case uint8:
		writeLenPrefixed(w, "uint")
		writeLenPrefixed(w, strconv.FormatUint(uint64(x), 10))
		return nil
	case uint16:
		writeLenPrefixed(w, "uint")
		writeLenPrefixed(w, strconv.FormatUint(uint64(x), 10))
		return nil
	case uint32:
		writeLenPrefixed(w, "uint")
		writeLenPrefixed(w, strconv.FormatUint(uint64(x), 10))
		return nil
	case uint64:
		writeLenPrefixed(w, "uint")
		writeLenPrefixed(w, strconv.FormatUint(x, 10))
		return nil
	case float32:
		writeLenPrefixed(w, "float32")
		writeLenPrefixed(w, strconv.FormatUint(uint64(math.Float32bits(x)), 16))
		return nil
	case float64:
		writeLenPrefixed(w, "float64")
		writeLenPrefixed(w, strconv.FormatUint(math.Float64bits(x), 16))
		return nil
	case time.Time:
		writeLenPrefixed(w, "time")
		_, off := x.Zone()
		writeLenPrefixed(w, x.Format(time.RFC3339Nano))
		writeLenPrefixed(w, strconv.Itoa(off))
		return nil
	case toml.LocalDate:
		writeLenPrefixed(w, "toml-date")
		writeLenPrefixed(w, x.String())
		return nil
	case toml.LocalTime:
		writeLenPrefixed(w, "toml-time")
		writeLenPrefixed(w, x.String())
		return nil
	case toml.LocalDateTime:
		writeLenPrefixed(w, "toml-datetime")
		writeLenPrefixed(w, x.String())
		return nil
	case []any:
		writeLenPrefixed(w, "arr")
		writeLenPrefixed(w, strconv.Itoa(len(x)))
		for _, item := range x {
			if err := hashCanonicalRawValue(w, item); err != nil {
				return err
			}
		}
		return nil
	case []string:
		writeLenPrefixed(w, "arr")
		writeLenPrefixed(w, strconv.Itoa(len(x)))
		for _, item := range x {
			if err := hashCanonicalRawValue(w, item); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		writeLenPrefixed(w, "map")
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeLenPrefixed(w, strconv.Itoa(len(keys)))
		for _, k := range keys {
			writeLenPrefixed(w, k)
			if err := hashCanonicalRawValue(w, x[k]); err != nil {
				return err
			}
		}
		return nil
	case map[string]string:
		writeLenPrefixed(w, "map")
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeLenPrefixed(w, strconv.Itoa(len(keys)))
		for _, k := range keys {
			writeLenPrefixed(w, k)
			if err := hashCanonicalRawValue(w, x[k]); err != nil {
				return err
			}
		}
		return nil
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice:
			writeLenPrefixed(w, "arr")
			writeLenPrefixed(w, strconv.Itoa(rv.Len()))
			for i := 0; i < rv.Len(); i++ {
				if err := hashCanonicalRawValue(w, rv.Index(i).Interface()); err != nil {
					return err
				}
			}
			return nil
		case reflect.Map:
			if rv.Type().Key().Kind() != reflect.String {
				return fmt.Errorf("unsupported non-string map key type %s", rv.Type().Key())
			}
			writeLenPrefixed(w, "map")
			mKeys := rv.MapKeys()
			keys := make([]string, len(mKeys))
			for i, mk := range mKeys {
				keys[i] = mk.String()
			}
			sort.Strings(keys)
			writeLenPrefixed(w, strconv.Itoa(len(keys)))
			for _, k := range keys {
				writeLenPrefixed(w, k)
				if err := hashCanonicalRawValue(w, rv.MapIndex(reflect.ValueOf(k)).Interface()); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("unsupported raw node value type %T", v)
		}
	}
}

func canonicalMaskedURL(maskedURL string) string {
	u, err := url.Parse(strings.TrimSpace(maskedURL))
	if err != nil {
		return strings.TrimSpace(maskedURL)
	}
	q := u.Query()
	if len(q) == 0 {
		return u.String()
	}
	keys := sortedQueryKeys(q)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, k+"="+v)
		}
	}
	u.RawQuery = strings.Join(parts, "&")
	return u.String()
}

func writeLenPrefixed(w interface{ Write([]byte) (int, error) }, s string) {
	_, _ = fmt.Fprintf(w, "%d:%s;", len(s), s)
}

func sortedMapKeys(m map[string]string) []string {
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

func sortedQueryKeys(q url.Values) []string {
	if len(q) == 0 {
		return nil
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func resolveHomeDir(homeDir string) string {
	if strings.TrimSpace(homeDir) != "" {
		return filepath.Clean(strings.TrimSpace(homeDir))
	}
	h, _ := os.UserHomeDir()
	return h
}

func cleanOrEmpty(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}
