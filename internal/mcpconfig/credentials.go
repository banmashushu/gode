package mcpconfig

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	rePureEnvVar       = regexp.MustCompile(`^\$\{[A-Z_][A-Z0-9_]*\}$`)
	rePureHeaderScheme = regexp.MustCompile(`(?i)^(Bearer|Basic|Token|ApiKey)\s+\$\{[A-Z_][A-Z0-9_]*\}$`)
	reAuthSchemePrefix = regexp.MustCompile(`(?i)^(Bearer|Basic|Token|ApiKey)\s+(.+)$`)
	reEmbeddedURI      = regexp.MustCompile(`(?i)(postgres|postgresql|mysql|redis|rediss|mongodb|mongodb\+srv|amqp|amqps|http|https|mssql|sqlserver|ftp|sftp)://[^\s'"]+`)
	reURIUserinfoRaw   = regexp.MustCompile(`(?i)((?:postgres|postgresql|mysql|redis|rediss|mongodb|mongodb\+srv|amqp|amqps|http|https|mssql|sqlserver|ftp|sftp)://)([^/@\s]+)@`)
	reJWT              = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]{4,}\.eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{3,}$`)
)

// CredentialIssue describes one secret/credential safety violation detected in a ServerSpec.
type CredentialIssue struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// IsPureEnvVar returns true iff s is strictly a single ${ENV_VAR} placeholder.
func IsPureEnvVar(s string) bool {
	return rePureEnvVar.MatchString(s)
}

// IsPureHeaderVarRef returns true iff v is strictly a pure ${ENV_VAR} reference
// or a standard auth scheme prefix + single ${ENV_VAR} (e.g. "Bearer ${API_TOKEN}").
// Mixed values like "Bearer ${PREFIX}_raw" or "${PREFIX}_raw" are rejected.
func IsPureHeaderVarRef(v string) bool {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return false
	}
	if rePureEnvVar.MatchString(trimmed) {
		return true
	}
	return rePureHeaderScheme.MatchString(trimmed)
}

// ExtractPureEnvVarName returns the variable name inside "${VAR}" when IsPureEnvVar is true.
func ExtractPureEnvVarName(s string) (string, bool) {
	if !IsPureEnvVar(s) {
		return "", false
	}
	return s[2 : len(s)-1], true
}

// ExtractBearerEnvVarName returns the variable name if v is strictly "Bearer ${VAR}".
func ExtractBearerEnvVarName(v string) (string, bool) {
	trimmed := strings.TrimSpace(v)
	m := reAuthSchemePrefix.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return "", false
	}
	if !strings.EqualFold(m[1], "Bearer") {
		return "", false
	}
	return ExtractPureEnvVarName(strings.TrimSpace(m[2]))
}

// IsSensitiveEnvKey reports whether an environment variable name is considered credential-bearing.
func IsSensitiveEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	exact := map[string]bool{
		"DATABASE_URL":        true,
		"DB_URL":              true,
		"POSTGRES_URL":        true,
		"MYSQL_URL":           true,
		"REDIS_URL":           true,
		"MONGO_URL":           true,
		"MONGODB_URI":         true,
		"AMQP_URL":            true,
		"DSN":                 true,
		"CONNECTION_STRING":   true,
		"TOKEN":               true,
		"ACCESS_TOKEN":        true,
		"REFRESH_TOKEN":       true,
		"ID_TOKEN":            true,
		"AUTH_TOKEN":          true,
		"API_KEY":             true,
		"APIKEY":              true,
		"SECRET":              true,
		"SECRET_KEY":          true,
		"CLIENT_SECRET":       true,
		"PASSWORD":            true,
		"PASSWD":              true,
		"PWD":                 true,
		"AUTH":                true,
		"AUTHORIZATION":       true,
		"BEARER":              true,
		"JWT":                 true,
		"COOKIE":              true,
		"SESSION":             true,
		"SESSION_ID":          true,
		"CRED":                true,
		"CREDENTIAL":          true,
		"CREDENTIALS":         true,
		"PRIVATE_KEY":         true,
		"ACCESS_KEY":          true,
		"SIGNING_KEY":         true,
		"WEBHOOK_SECRET":      true,
		"GODE_INTERNAL_TOKEN": true,
	}
	if exact[upper] {
		return true
	}
	suffixes := []string{
		"_TOKEN", "_KEY", "_APIKEY", "_SECRET", "_PASSWORD", "_PASSWD",
		"_PWD", "_AUTH", "_AUTHORIZATION", "_CRED", "_CREDENTIAL", "_CREDENTIALS",
		"_DSN", "_CONNECTION_STRING", "_DATABASE_URL", "_COOKIE", "_JWT",
		"_BEARER", "_SIG", "_SIGNATURE", "_PRIVATE_KEY",
	}
	for _, suf := range suffixes {
		if strings.HasSuffix(upper, suf) {
			return true
		}
	}
	return false
}

func isSensitiveQueryParam(name string) bool {
	norm := strings.ToLower(strings.TrimSpace(name))
	norm = strings.ReplaceAll(norm, "-", "_")
	if norm == "" {
		return false
	}
	exact := map[string]bool{
		"token":         true,
		"access_token":  true,
		"refresh_token": true,
		"id_token":      true,
		"auth_token":    true,
		"api_key":       true,
		"apikey":        true,
		"key":           true,
		"secret":        true,
		"client_secret": true,
		"auth":          true,
		"authorization": true,
		"password":      true,
		"passwd":        true,
		"pwd":           true,
		"sig":           true,
		"signature":     true,
		"cred":          true,
		"credential":    true,
		"credentials":   true,
		"jwt":           true,
		"bearer":        true,
		"private_key":   true,
		"cookie":        true,
		"session":       true,
		"session_id":    true,
	}
	if exact[norm] {
		return true
	}
	for _, suf := range []string{"_token", "_key", "_apikey", "_secret", "_password", "_passwd", "_pwd", "_auth", "_sig", "_signature", "_cred", "_credential", "_jwt", "_bearer"} {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}
	return false
}

func isSensitiveCLIFlag(flag string) bool {
	f := strings.ToLower(strings.TrimSpace(flag))
	f = strings.TrimLeft(f, "-")
	f = strings.ReplaceAll(f, "-", "_")
	if f == "" {
		return false
	}
	exact := map[string]bool{
		"token":             true,
		"access_token":      true,
		"refresh_token":     true,
		"auth_token":        true,
		"api_key":           true,
		"apikey":            true,
		"key":               true,
		"secret":            true,
		"client_secret":     true,
		"password":          true,
		"passwd":            true,
		"pwd":               true,
		"auth":              true,
		"authorization":     true,
		"bearer":            true,
		"jwt":               true,
		"cred":              true,
		"credential":        true,
		"credentials":       true,
		"dsn":               true,
		"connection_string": true,
		"database_url":      true,
		"private_key":       true,
	}
	if exact[f] {
		return true
	}
	for _, suf := range []string{"_token", "_api_key", "_apikey", "_secret", "_password", "_passwd", "_pwd", "_auth", "_cred", "_credential", "_dsn"} {
		if strings.HasSuffix(f, suf) {
			return true
		}
	}
	return false
}

// IsInternalGatewayLeak reports whether spec references Gode's internal localhost
// MCP gateway endpoint (127.0.0.1:64345) or internal authentication token.
func IsInternalGatewayLeak(spec ServerSpec) []CredentialIssue {
	var issues []CredentialIssue
	if isInternalGatewayURL(spec.URL) {
		issues = append(issues, CredentialIssue{
			Field:  "url",
			Reason: "references Gode internal MCP gateway endpoint",
		})
	}
	if containsInternalTokenMarker(spec.URL) {
		issues = append(issues, CredentialIssue{
			Field:  "url",
			Reason: "references Gode internal gateway token",
		})
	}
	for _, k := range sortedMapKeys(spec.Headers) {
		v := spec.Headers[k]
		if strings.EqualFold(strings.TrimSpace(k), "X-Gode-Internal-Token") ||
			containsInternalTokenMarker(k) || containsInternalTokenMarker(v) {
			issues = append(issues, CredentialIssue{
				Field:  "headers." + k,
				Reason: "references Gode internal gateway token",
			})
		}
	}
	for i, arg := range spec.Args {
		if isInternalGatewayURL(arg) || containsInternalTokenMarker(arg) {
			issues = append(issues, CredentialIssue{
				Field:  fmt.Sprintf("args[%d]", i),
				Reason: "references Gode internal gateway endpoint or token",
			})
		}
	}
	for _, k := range sortedMapKeys(spec.Env) {
		v := spec.Env[k]
		if strings.EqualFold(strings.TrimSpace(k), "GODE_INTERNAL_TOKEN") ||
			containsInternalTokenMarker(k) || containsInternalTokenMarker(v) || isInternalGatewayURL(v) {
			issues = append(issues, CredentialIssue{
				Field:  "env." + k,
				Reason: "references Gode internal gateway endpoint or token",
			})
		}
	}
	return issues
}

func isInternalGatewayURL(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "127.0.0.1:64345") ||
		strings.Contains(lower, "localhost:64345") ||
		strings.Contains(lower, "[::1]:64345")
}

// IsGodeOwnGatewayURL reports whether rawURL points to Gode's own local Passenger
// HTTP/SSE MCP gateway (loopback host serving /mcp or /sse, e.g. http://127.0.0.1:64345/mcp).
func IsGodeOwnGatewayURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return false
	}
	path := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Path)), "/")
	return path == "/mcp" || path == "/sse"
}

// IsGodeOwnGatewaySpec reports whether an external "gode" entry corresponds to Gode's
// own local Passenger MCP gateway rather than a conflicting third-party server.
func IsGodeOwnGatewaySpec(spec ServerSpec) bool {
	if strings.TrimSpace(spec.Command) != "" {
		return false
	}
	if IsGodeOwnGatewayURL(spec.URL) {
		return true
	}
	for k := range spec.Headers {
		if strings.EqualFold(strings.TrimSpace(k), "X-Gode-Internal-Token") {
			return true
		}
	}
	return false
}

func containsInternalTokenMarker(s string) bool {
	upper := strings.ToUpper(s)
	return strings.Contains(upper, "GODE_INTERNAL_TOKEN") ||
		strings.Contains(upper, "X-GODE-INTERNAL-TOKEN")
}

// AuditCredentials checks spec against the project-safe credential whitelist (P0-4).
// Returned issues NEVER contain plaintext secret values.
func AuditCredentials(spec ServerSpec) []CredentialIssue {
	var issues []CredentialIssue

	// 1. Internal Gode gateway URL or token.
	issues = append(issues, IsInternalGatewayLeak(spec)...)

	// 2. URL userinfo & sensitive query parameters.
	if rawURL := strings.TrimSpace(spec.URL); rawURL != "" {
		issues = append(issues, auditURLString("url", rawURL)...)
	}

	// 3. Headers: every header value must be a pure variable reference.
	for _, k := range sortedMapKeys(spec.Headers) {
		if strings.EqualFold(strings.TrimSpace(k), "X-Gode-Internal-Token") {
			continue // already reported by IsInternalGatewayLeak
		}
		v := spec.Headers[k]
		if !IsPureHeaderVarRef(v) {
			issues = append(issues, CredentialIssue{
				Field:  "headers." + k,
				Reason: "header value must be a pure ${ENV_VAR} reference (no plaintext or mixed literals)",
			})
		}
	}

	// 4. STDIO args: URIs with credentials, sensitive CLI flags, KEY=VAL secrets, JWTs, auth headers.
	for i := 0; i < len(spec.Args); i++ {
		arg := spec.Args[i]
		field := fmt.Sprintf("args[%d]", i)

		// Check embedded or full URIs with credentials.
		reportedURI := false
		for _, uri := range findEmbeddedURIs(arg) {
			if uriHasCredentials(uri) {
				issues = append(issues, CredentialIssue{
					Field:  field,
					Reason: "argument contains URI with embedded credentials",
				})
				reportedURI = true
				break
			}
		}

		// Check --flag=value or -flag=value.
		if strings.HasPrefix(arg, "-") {
			if eq := strings.IndexByte(arg, '='); eq > 0 {
				flagName := arg[:eq]
				val := arg[eq+1:]
				if isSensitiveCLIFlag(flagName) {
					if !IsPureEnvVar(val) {
						issues = append(issues, CredentialIssue{
							Field:  field,
							Reason: fmt.Sprintf("flag %s contains non-variable credential value", flagName),
						})
					}
					continue
				}
				if isHeaderFlag(flagName) {
					if headerArgHasPlaintextSecret(val) {
						issues = append(issues, CredentialIssue{
							Field:  field,
							Reason: fmt.Sprintf("flag %s contains non-variable header credential", flagName),
						})
						continue
					}
					if strings.Contains(val, ":") {
						continue
					}
				}
				// For unknown --flag=value (or non-header --header=value), still inspect val for JWT / secret patterns.
				valTrim := strings.TrimSpace(val)
				if reJWT.MatchString(valTrim) {
					issues = append(issues, CredentialIssue{
						Field:  field,
						Reason: fmt.Sprintf("flag %s appears to contain a raw JWT token", flagName),
					})
				} else if reAuthSchemePrefix.MatchString(valTrim) && !IsPureHeaderVarRef(valTrim) {
					issues = append(issues, CredentialIssue{
						Field:  field,
						Reason: fmt.Sprintf("flag %s contains non-variable credential value", flagName),
					})
				} else if !reportedURI && !containsInternalTokenMarker(valTrim) && valueLooksSecret(valTrim) {
					issues = append(issues, CredentialIssue{
						Field:  field,
						Reason: fmt.Sprintf("flag %s contains embedded credentials", flagName),
					})
				}
				continue
			}

			// Check --flag <nextArg>.
			if isSensitiveCLIFlag(arg) && i+1 < len(spec.Args) {
				nextVal := spec.Args[i+1]
				if !IsPureEnvVar(nextVal) {
					issues = append(issues, CredentialIssue{
						Field:  fmt.Sprintf("args[%d]", i+1),
						Reason: fmt.Sprintf("value for flag %s must be a pure ${ENV_VAR} reference", arg),
					})
				}
				i++
				continue
			}
			if isHeaderFlag(arg) && i+1 < len(spec.Args) {
				nextVal := spec.Args[i+1]
				if headerArgHasPlaintextSecret(nextVal) {
					issues = append(issues, CredentialIssue{
						Field:  fmt.Sprintf("args[%d]", i+1),
						Reason: fmt.Sprintf("value for flag %s contains non-variable header credential", arg),
					})
				}
				i++
				continue
			}
		} else if eq := strings.IndexByte(arg, '='); eq > 0 {
			// Check KEY=VALUE argument where KEY is sensitive or VALUE looks secret.
			k := arg[:eq]
			v := arg[eq+1:]
			if isEnvKeyIdentifier(k) && IsSensitiveEnvKey(k) {
				if !IsPureEnvVar(v) {
					issues = append(issues, CredentialIssue{
						Field:  field,
						Reason: fmt.Sprintf("key-value argument %s contains non-variable credential", k),
					})
				}
				continue
			}
			vTrim := strings.TrimSpace(v)
			if reJWT.MatchString(vTrim) {
				issues = append(issues, CredentialIssue{
					Field:  field,
					Reason: "argument appears to contain a raw JWT token",
				})
				continue
			}
			if reAuthSchemePrefix.MatchString(vTrim) && !IsPureHeaderVarRef(vTrim) {
				issues = append(issues, CredentialIssue{
					Field:  field,
					Reason: "argument contains non-variable credential value",
				})
				continue
			}
			if !reportedURI && !containsInternalTokenMarker(vTrim) && valueLooksSecret(vTrim) {
				issues = append(issues, CredentialIssue{
					Field:  field,
					Reason: "argument contains embedded credentials",
				})
				continue
			}
		}

		argTrim := strings.TrimSpace(arg)
		if reJWT.MatchString(argTrim) {
			issues = append(issues, CredentialIssue{
				Field:  field,
				Reason: "argument appears to contain a raw JWT token",
			})
		} else if reAuthSchemePrefix.MatchString(argTrim) && !IsPureHeaderVarRef(argTrim) {
			issues = append(issues, CredentialIssue{
				Field:  field,
				Reason: "argument contains non-variable credential value",
			})
		}
	}

	// 5. Env map: sensitive keys must use pure ${VAR} references; any env value with credential URI/secret is blocked.
	for _, k := range sortedMapKeys(spec.Env) {
		if strings.EqualFold(strings.TrimSpace(k), "GODE_INTERNAL_TOKEN") {
			continue // already reported
		}
		v := spec.Env[k]
		if IsSensitiveEnvKey(k) {
			if !IsPureEnvVar(v) {
				issues = append(issues, CredentialIssue{
					Field:  "env." + k,
					Reason: "sensitive environment variable must be a pure ${ENV_VAR} reference",
				})
			}
			continue
		}
		if valueLooksSecret(v) && !IsPureEnvVar(v) {
			issues = append(issues, CredentialIssue{
				Field:  "env." + k,
				Reason: "environment value contains embedded credentials",
			})
		}
	}

	return issues
}

func auditURLString(fieldPrefix, rawURL string) []CredentialIssue {
	var issues []CredentialIssue
	u, err := url.Parse(rawURL)
	if err != nil {
		if reURIUserinfoRaw.MatchString(rawURL) {
			issues = append(issues, CredentialIssue{
				Field:  fieldPrefix,
				Reason: "URL contains embedded userinfo credentials",
			})
		}
		if qIdx := strings.IndexByte(rawURL, '?'); qIdx >= 0 {
			qPart := rawURL[qIdx+1:]
			if fIdx := strings.IndexByte(qPart, '#'); fIdx >= 0 {
				qPart = qPart[:fIdx]
			}
			if q, qerr := url.ParseQuery(qPart); qerr == nil {
				issues = append(issues, auditURLQuery(fieldPrefix, q)...)
			}
		}
		return issues
	}
	if u.User != nil {
		issues = append(issues, CredentialIssue{
			Field:  fieldPrefix,
			Reason: "URL contains embedded userinfo credentials",
		})
	}
	issues = append(issues, auditURLQuery(fieldPrefix, u.Query())...)
	return issues
}

func auditURLQuery(fieldPrefix string, q url.Values) []CredentialIssue {
	var issues []CredentialIssue
	for _, k := range sortedQueryKeys(q) {
		if !isSensitiveQueryParam(k) {
			continue
		}
		for _, v := range q[k] {
			if !IsPureEnvVar(v) {
				issues = append(issues, CredentialIssue{
					Field:  fieldPrefix + ".query." + k,
					Reason: fmt.Sprintf("sensitive query parameter %q must be a pure ${ENV_VAR} reference", k),
				})
				break
			}
		}
	}
	return issues
}

func findEmbeddedURIs(s string) []string {
	return reEmbeddedURI.FindAllString(s, -1)
}

func uriHasCredentials(rawURI string) bool {
	if reURIUserinfoRaw.MatchString(rawURI) {
		return true
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return false
	}
	if u.User != nil {
		return true
	}
	q := u.Query()
	for k, vals := range q {
		if !isSensitiveQueryParam(k) {
			continue
		}
		for _, v := range vals {
			if !IsPureEnvVar(v) {
				return true
			}
		}
	}
	return false
}

func isHeaderFlag(flag string) bool {
	f := strings.ToLower(strings.TrimLeft(strings.TrimSpace(flag), "-"))
	return f == "h" || f == "header"
}

func isEnvKeyIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func headerArgHasPlaintextSecret(val string) bool {
	idx := strings.IndexByte(val, ':')
	if idx <= 0 {
		return false
	}
	hVal := strings.TrimSpace(val[idx+1:])
	if hVal == "" {
		return false
	}
	return !IsPureHeaderVarRef(hVal)
}

func valueLooksSecret(v string) bool {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || IsPureEnvVar(trimmed) {
		return false
	}
	for _, uri := range findEmbeddedURIs(trimmed) {
		if uriHasCredentials(uri) {
			return true
		}
	}
	if reAuthSchemePrefix.MatchString(trimmed) && !IsPureHeaderVarRef(trimmed) {
		return true
	}
	if reJWT.MatchString(trimmed) {
		return true
	}
	if containsInternalTokenMarker(trimmed) {
		return true
	}
	return false
}

// MaskSpecForDisplay returns a deep-copied ServerSpec with all plaintext credentials
// masked so UI cards, discovery tables, Diff previews, confirm dialogs, and logs
// never leak raw secrets.
func MaskSpecForDisplay(spec ServerSpec) ServerSpec {
	out := spec.Clone()
	if out.URL != "" {
		out.URL = MaskURL(out.URL)
	}
	if len(out.Headers) > 0 {
		masked := make(map[string]string, len(out.Headers))
		for k, v := range out.Headers {
			if strings.EqualFold(strings.TrimSpace(k), "X-Gode-Internal-Token") {
				masked[k] = "***"
			} else {
				masked[k] = MaskHeaderValue(v)
			}
		}
		out.Headers = masked
	}
	if len(out.Args) > 0 {
		out.Args = MaskArgs(out.Args)
	}
	if len(out.Env) > 0 {
		out.Env = MaskEnv(out.Env)
	}
	return out
}

// MaskURL masks userinfo and sensitive query parameter values in a URL string
// while preserving scheme, host, path, and pure ${ENV_VAR} references.
func MaskURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return maskURLRawFallback(trimmed)
	}

	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	if u.User != nil {
		if _, hasPwd := u.User.Password(); hasPwd {
			b.WriteString("***:***@")
		} else {
			b.WriteString("***@")
		}
	}
	b.WriteString(u.Host)
	b.WriteString(u.EscapedPath())

	if u.RawQuery != "" {
		maskedPairs := maskRawQuery(u.RawQuery)
		b.WriteByte('?')
		b.WriteString(maskedPairs)
	}
	if u.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(u.Fragment)
	}
	return b.String()
}

func maskRawQuery(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			continue
		}
		kRaw := part[:eq]
		vRaw := part[eq+1:]
		kDec, err := url.QueryUnescape(kRaw)
		if err != nil {
			kDec = kRaw
		}
		vDec, err := url.QueryUnescape(vRaw)
		if err != nil {
			vDec = vRaw
		}
		if isSensitiveQueryParam(kDec) && !IsPureEnvVar(vDec) {
			parts[i] = kRaw + "=***"
		}
	}
	return strings.Join(parts, "&")
}

func maskURLRawFallback(s string) string {
	s = reURIUserinfoRaw.ReplaceAllString(s, "${1}***:***@")
	if qIdx := strings.IndexByte(s, '?'); qIdx >= 0 {
		qPart := s[qIdx+1:]
		frag := ""
		if fIdx := strings.IndexByte(qPart, '#'); fIdx >= 0 {
			frag = qPart[fIdx:]
			qPart = qPart[:fIdx]
		}
		s = s[:qIdx+1] + maskRawQuery(qPart) + frag
	}
	return s
}

// MaskHeaderValue masks a header value unless it is strictly a pure variable reference.
func MaskHeaderValue(val string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return ""
	}
	if IsPureHeaderVarRef(trimmed) {
		return trimmed
	}
	if m := reAuthSchemePrefix.FindStringSubmatch(trimmed); len(m) == 3 {
		return m[1] + " ***"
	}
	return "***"
}

// MaskArgs returns a copy of args with credential-bearing URIs, CLI flag values,
// KEY=VALUE secrets, and raw JWTs masked.
func MaskArgs(args []string) []string {
	if args == nil {
		return nil
	}
	out := make([]string, len(args))
	copy(out, args)

	for i := 0; i < len(out); i++ {
		origArg := out[i]
		arg := origArg

		// Mask any embedded URIs with credentials.
		arg = reEmbeddedURI.ReplaceAllStringFunc(arg, func(match string) string {
			if uriHasCredentials(match) {
				return MaskURL(match)
			}
			return match
		})

		if strings.HasPrefix(arg, "-") {
			if eq := strings.IndexByte(arg, '='); eq > 0 {
				flagName := arg[:eq]
				val := arg[eq+1:]
				if isSensitiveCLIFlag(flagName) {
					if !IsPureEnvVar(val) {
						out[i] = flagName + "=***"
					} else {
						out[i] = arg
					}
					continue
				}
				if isHeaderFlag(flagName) && strings.Contains(val, ":") {
					out[i] = flagName + "=" + maskHeaderArgValue(val)
					continue
				}
				// Still mask raw JWTs, auth schemes, or secret-looking values on unknown --flag=value args.
				valTrim := strings.TrimSpace(val)
				if reJWT.MatchString(valTrim) || (reAuthSchemePrefix.MatchString(valTrim) && !IsPureHeaderVarRef(valTrim)) {
					out[i] = flagName + "=" + MaskHeaderValue(valTrim)
					continue
				}
				if arg == origArg && valueLooksSecret(valTrim) {
					out[i] = flagName + "=***"
					continue
				}
				out[i] = arg
				continue
			}

			out[i] = arg
			if isSensitiveCLIFlag(arg) && i+1 < len(out) {
				if !IsPureEnvVar(out[i+1]) {
					out[i+1] = "***"
				}
				i++
				continue
			}
			if isHeaderFlag(arg) && i+1 < len(out) {
				out[i+1] = maskHeaderArgValue(out[i+1])
				i++
				continue
			}
			continue
		}

		if eq := strings.IndexByte(arg, '='); eq > 0 {
			k := arg[:eq]
			v := arg[eq+1:]
			if isEnvKeyIdentifier(k) && IsSensitiveEnvKey(k) && !IsPureEnvVar(v) {
				out[i] = k + "=***"
				continue
			}
			vTrim := strings.TrimSpace(v)
			if reJWT.MatchString(vTrim) || (reAuthSchemePrefix.MatchString(vTrim) && !IsPureHeaderVarRef(vTrim)) {
				out[i] = k + "=" + MaskHeaderValue(vTrim)
				continue
			}
			if arg == origArg && valueLooksSecret(vTrim) {
				out[i] = k + "=***"
				continue
			}
		}

		if reJWT.MatchString(strings.TrimSpace(arg)) ||
			(reAuthSchemePrefix.MatchString(strings.TrimSpace(arg)) && !IsPureHeaderVarRef(arg)) {
			out[i] = MaskHeaderValue(arg)
			continue
		}

		out[i] = arg
	}
	return out
}

func maskHeaderArgValue(val string) string {
	idx := strings.IndexByte(val, ':')
	if idx <= 0 {
		return val
	}
	name := val[:idx]
	hVal := strings.TrimSpace(val[idx+1:])
	return name + ": " + MaskHeaderValue(hVal)
}

// MaskEnv returns a copy of env with sensitive keys and secret-looking values masked
// unless they are pure ${ENV_VAR} references.
func MaskEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if strings.EqualFold(strings.TrimSpace(k), "GODE_INTERNAL_TOKEN") {
			out[k] = "***"
			continue
		}
		if IsSensitiveEnvKey(k) {
			if IsPureEnvVar(v) {
				out[k] = v
			} else {
				out[k] = "***"
			}
			continue
		}
		if valueLooksSecret(v) {
			// Mask credential URIs nicely if it's a URI; otherwise "***".
			masked := reEmbeddedURI.ReplaceAllStringFunc(v, func(match string) string {
				if uriHasCredentials(match) {
					return MaskURL(match)
				}
				return match
			})
			if masked != v {
				out[k] = masked
			} else {
				out[k] = "***"
			}
			continue
		}
		out[k] = v
	}
	return out
}
