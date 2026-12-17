package mcpconfig

import (
	"strings"
	"testing"
)

func TestIsPureEnvVarAndHeaderVarRef(t *testing.T) {
	validEnv := []string{"${API_TOKEN}", "${_PRIVATE_1}", "${A}"}
	for _, s := range validEnv {
		if !IsPureEnvVar(s) {
			t.Errorf("IsPureEnvVar(%q) = false, want true", s)
		}
	}
	invalidEnv := []string{
		"", "API_TOKEN", "$API_TOKEN", "${api_token}", "${1ABC}",
		"${PREFIX}_raw", "prefix_${VAR}", "${A}${B}", " ${VAR} ", "${VAR:-default}",
	}
	for _, s := range invalidEnv {
		if IsPureEnvVar(s) {
			t.Errorf("IsPureEnvVar(%q) = true, want false", s)
		}
	}

	validHdr := []string{
		"${API_TOKEN}",
		"Bearer ${API_TOKEN}",
		"bearer ${API_TOKEN}",
		"Basic ${BASIC_CRED}",
		"Token ${SVC_TOKEN}",
		"ApiKey ${MY_KEY}",
	}
	for _, s := range validHdr {
		if !IsPureHeaderVarRef(s) {
			t.Errorf("IsPureHeaderVarRef(%q) = false, want true", s)
		}
	}
	invalidHdr := []string{
		"",
		"Bearer sk-live-12345",
		"Bearer ${PREFIX}_raw",
		"Bearer raw_${SUFFIX}",
		"Bearer ${A} ${B}",
		"${PREFIX}_raw",
		"raw-secret-value",
		"Custom ${VAR}",
	}
	for _, s := range invalidHdr {
		if IsPureHeaderVarRef(s) {
			t.Errorf("IsPureHeaderVarRef(%q) = true, want false", s)
		}
	}
}

func TestAuditCredentialsCatchesAllSecretPatterns(t *testing.T) {
	const (
		rawSecret = "SUPER_RAW_SECRET_999"
		rawDBPass = "DbP@ssW0rd42"
		rawJWT    = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature_payload_xyz"
	)

	cases := []struct {
		name      string
		spec      ServerSpec
		wantCount int
		wantField string
	}{
		{
			name: "safe pure env refs pass",
			spec: ServerSpec{
				Name:      "devops",
				Transport: TransportHTTP,
				URL:       "https://mcp.example.com/v1?token=${MCP_TOKEN}&env=prod",
				AuthMode:  AuthEnvRef,
				Headers: map[string]string{
					"Authorization": "Bearer ${MCP_BEARER}",
					"X-API-Key":     "${MCP_KEY}",
				},
			},
			wantCount: 0,
		},
		{
			name: "safe stdio pure env refs pass",
			spec: ServerSpec{
				Name:      "db-helper",
				Transport: TransportStdio,
				Command:   "npx",
				Args:      []string{"-y", "@example/mcp", "--token", "${DB_TOKEN}", "--api-key=${API_KEY}"},
				Env: map[string]string{
					"DATABASE_URL": "${DB_DSN}",
					"API_SECRET":   "${API_SECRET}",
					"NODE_ENV":     "production",
				},
			},
			wantCount: 0,
		},
		{
			name: "url userinfo blocked",
			spec: ServerSpec{
				Name:      "s1",
				Transport: TransportHTTP,
				URL:       "https://alice:" + rawSecret + "@mcp.example.com/mcp",
			},
			wantCount: 1,
			wantField: "url",
		},
		{
			name: "url sensitive query params blocked",
			spec: ServerSpec{
				Name:      "s2",
				Transport: TransportHTTP,
				URL:       "https://mcp.example.com/mcp?access_token=" + rawSecret + "&sig=abc123&pwd=123",
			},
			wantCount: 3,
			wantField: "url.query.access_token",
		},
		{
			name: "internal gateway url and token blocked",
			spec: ServerSpec{
				Name:      "s3",
				Transport: TransportHTTP,
				URL:       "http://127.0.0.1:64345/mcp",
				Headers:   map[string]string{"X-Gode-Internal-Token": rawSecret},
				Env:       map[string]string{"GODE_INTERNAL_TOKEN": rawSecret},
			},
			wantCount: 3,
			wantField: "url",
		},
		{
			name: "mixed header var and literal blocked",
			spec: ServerSpec{
				Name:      "s4",
				Transport: TransportHTTP,
				URL:       "https://mcp.example.com/mcp",
				Headers:   map[string]string{"Authorization": "Bearer ${PREFIX}_raw"},
			},
			wantCount: 1,
			wantField: "headers.Authorization",
		},
		{
			name: "stdio postgres uri in args blocked",
			spec: ServerSpec{
				Name:      "pg",
				Transport: TransportStdio,
				Command:   "mcp-postgres",
				Args:      []string{"postgres://admin:" + rawDBPass + "@db.internal:5432/prod"},
			},
			wantCount: 1,
			wantField: "args[0]",
		},
		{
			name: "stdio redis and amqp and https uris in args blocked",
			spec: ServerSpec{
				Name:      "multi-uri",
				Transport: TransportStdio,
				Command:   "tool",
				Args: []string{
					"--redis=redis://:secret@10.0.0.2:6379/0",
					"amqp://guest:guest@broker:5672/",
					"mongodb://u:p@mongo:27017/app",
					"mysql://root:pw@mysql:3306/db",
					"postgresql://u:p@pg:5432/db",
					"https://api.example.com/hook?api_key=rawkey",
				},
			},
			wantCount: 6,
			wantField: "args[0]",
		},
		{
			name: "stdio cli flags with raw secrets blocked",
			spec: ServerSpec{
				Name:      "cli",
				Transport: TransportStdio,
				Command:   "tool",
				Args: []string{
					"--token", rawSecret,
					"--api-key=" + rawSecret,
					"--secret", "s",
					"--password=p",
					"--auth", "a",
				},
			},
			wantCount: 5,
			wantField: "args[1]",
		},
		{
			name: "sensitive env keys with non-var values blocked",
			spec: ServerSpec{
				Name:      "env",
				Transport: TransportStdio,
				Command:   "tool",
				Env: map[string]string{
					"DATABASE_URL":  "postgres://u:" + rawDBPass + "@host/db",
					"GITHUB_TOKEN":  rawSecret,
					"OPENAI_KEY":    rawSecret,
					"STRIPE_SECRET": rawSecret,
					"DB_PASSWORD":   rawDBPass,
					"RAW_JWT_BLOB":  rawJWT,
				},
			},
			wantCount: 6,
			wantField: "env.DATABASE_URL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := AuditCredentials(tc.spec)
			if len(issues) != tc.wantCount {
				t.Fatalf("AuditCredentials() got %d issues %+v, want %d", len(issues), issues, tc.wantCount)
			}
			if tc.wantField != "" {
				found := false
				for _, iss := range issues {
					if iss.Field == tc.wantField {
						found = true
					}
					// Verify ZERO plaintext secret leakage in issue reasons!
					for _, secret := range []string{rawSecret, rawDBPass, rawJWT} {
						if strings.Contains(iss.Reason, secret) || strings.Contains(iss.Field, secret) {
							t.Fatalf("credential issue leaked plaintext secret %q: %+v", secret, iss)
						}
					}
				}
				if !found {
					t.Errorf("expected issue field %q in %+v", tc.wantField, issues)
				}
			}
		})
	}
}

func TestMaskSpecAndDigestsZeroPlaintextLeakage(t *testing.T) {
	const (
		secUser = "alice_secret_user"
		secPass = "p@ss_secret_888"
		secTok  = "tok_live_999999"
		secHdr  = "hdr_secret_777"
		secArg  = "arg_secret_666"
		secEnv  = "env_secret_555"
	)

	spec := ServerSpec{
		Name:      "devops",
		Transport: TransportStdio,
		URL:       "https://" + secUser + ":" + secPass + "@mcp.example.com/v1?token=" + secTok + "&safe=${SAFE_VAR}&mode=fast",
		AuthMode:  AuthHeader,
		Headers: map[string]string{
			"Authorization":         "Bearer " + secHdr,
			"X-Var-Only":            "${PURE_HDR}",
			"X-Mixed":               "Bearer ${PREFIX}_" + secHdr,
			"X-Gode-Internal-Token": secTok,
		},
		Command: "/usr/local/bin/mcp-srv",
		Args: []string{
			"--token", secArg,
			"--api-key=" + secArg,
			"--keep", "${KEEP_VAR}",
			"postgres://" + secUser + ":" + secPass + "@db.local:5432/prod",
		},
		Env: map[string]string{
			"DATABASE_URL": "postgres://" + secUser + ":" + secPass + "@db.local:5432/prod",
			"API_TOKEN":    secEnv,
			"PURE_TOKEN":   "${PURE_TOK}",
			"NODE_ENV":     "production",
		},
	}

	masked := MaskSpecForDisplay(spec)
	// Confirm pure env vars and non-secret fields are preserved.
	if masked.Headers["X-Var-Only"] != "${PURE_HDR}" {
		t.Fatalf("pure header var was unexpectedly masked: %q", masked.Headers["X-Var-Only"])
	}
	if masked.Headers["Authorization"] != "Bearer ***" {
		t.Fatalf("Authorization masked = %q, want %q", masked.Headers["Authorization"], "Bearer ***")
	}
	if masked.Env["PURE_TOKEN"] != "${PURE_TOK}" || masked.Env["NODE_ENV"] != "production" {
		t.Fatalf("safe env values corrupted: %+v", masked.Env)
	}
	if masked.Args[4] != "${KEEP_VAR}" {
		t.Fatalf("pure arg var was masked: %+v", masked.Args)
	}

	// Confirm ZERO plaintext secrets survive anywhere in masked spec or digests.
	cfgDigest := ComputeConfigDigest(spec)
	credDigest := ComputeCredentialDigest(spec)
	joined := strings.Join([]string{
		masked.URL,
		masked.Headers["Authorization"],
		masked.Headers["X-Mixed"],
		masked.Headers["X-Gode-Internal-Token"],
		strings.Join(masked.Args, " "),
		masked.Env["DATABASE_URL"],
		masked.Env["API_TOKEN"],
		cfgDigest,
		credDigest,
	}, "\n")
	for _, secret := range []string{secUser, secPass, secTok, secHdr, secArg, secEnv} {
		if strings.Contains(joined, secret) {
			t.Fatalf("plaintext secret %q leaked into masked output or digests:\n%s", secret, joined)
		}
	}

	// Changing ONLY a secret value changes CredentialDigest but NOT ConfigDigest.
	spec2 := spec.Clone()
	spec2.Env["API_TOKEN"] = "different_secret_value"
	if ComputeConfigDigest(spec) != ComputeConfigDigest(spec2) {
		t.Fatalf("ConfigDigest changed when only secret env value changed")
	}
	if ComputeCredentialDigest(spec) == ComputeCredentialDigest(spec2) {
		t.Fatalf("CredentialDigest did not change when secret env value changed")
	}

	// Map insertion order independence.
	specA := ServerSpec{
		Name:      "s",
		Transport: TransportStdio,
		Command:   "cmd",
		Env:       map[string]string{"A": "1", "B": "2", "SECRET_TOKEN": "xyz"},
	}
	specB := ServerSpec{
		Name:      "s",
		Transport: TransportStdio,
		Command:   "cmd",
		Env:       map[string]string{"SECRET_TOKEN": "xyz", "B": "2", "A": "1"},
	}
	if ComputeConfigDigest(specA) != ComputeConfigDigest(specB) {
		t.Fatalf("ConfigDigest not order-independent")
	}
	if ComputeCredentialDigest(specA) != ComputeCredentialDigest(specB) {
		t.Fatalf("CredentialDigest not order-independent")
	}
}

func TestUnknownFlagValueJWTAndAuthSchemeCaughtAndMasked(t *testing.T) {
	const (
		shortJWT  = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig"
		rawBearer = "sk-live-secret-99999"
		rawKeyVal = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIyIn0.abc"
	)

	spec := ServerSpec{
		Name:      "custom-flags",
		Transport: TransportStdio,
		Command:   "my-mcp",
		Args: []string{
			"--custom=" + shortJWT,
			"--custom=Bearer " + rawBearer,
			"--safe-var=Bearer ${SAFE_TOKEN}",
			"--normal=hello",
			"CUSTOM_BLOB=" + rawKeyVal,
			"Bearer " + rawBearer,
		},
	}

	issues := AuditCredentials(spec)
	if len(issues) != 4 {
		t.Fatalf("expected 4 credential issues, got %d: %+v", len(issues), issues)
	}
	wantFields := map[string]bool{
		"args[0]": true,
		"args[1]": true,
		"args[4]": true,
		"args[5]": true,
	}
	for _, iss := range issues {
		if !wantFields[iss.Field] {
			t.Errorf("unexpected issue field %q: %+v", iss.Field, iss)
		}
		delete(wantFields, iss.Field)
		for _, secret := range []string{shortJWT, rawBearer, rawKeyVal} {
			if strings.Contains(iss.Reason, secret) || strings.Contains(iss.Field, secret) {
				t.Fatalf("issue leaked plaintext secret %q: %+v", secret, iss)
			}
		}
	}
	if len(wantFields) != 0 {
		t.Fatalf("missing expected issue fields: %+v (issues=%+v)", wantFields, issues)
	}

	masked := MaskArgs(spec.Args)
	if masked[0] != "--custom=***" {
		t.Errorf("masked[0] = %q, want %q", masked[0], "--custom=***")
	}
	if masked[1] != "--custom=Bearer ***" {
		t.Errorf("masked[1] = %q, want %q", masked[1], "--custom=Bearer ***")
	}
	if masked[2] != "--safe-var=Bearer ${SAFE_TOKEN}" {
		t.Errorf("safe env ref arg altered: %q", masked[2])
	}
	if masked[3] != "--normal=hello" {
		t.Errorf("normal arg altered: %q", masked[3])
	}
	if masked[4] != "CUSTOM_BLOB=***" {
		t.Errorf("masked[4] = %q, want %q", masked[4], "CUSTOM_BLOB=***")
	}
	if masked[5] != "Bearer ***" {
		t.Errorf("masked[5] = %q, want %q", masked[5], "Bearer ***")
	}
	joined := strings.Join(masked, " ")
	for _, secret := range []string{shortJWT, rawBearer, rawKeyVal} {
		if strings.Contains(joined, secret) {
			t.Fatalf("MaskArgs leaked plaintext secret %q: %v", secret, masked)
		}
	}
}
