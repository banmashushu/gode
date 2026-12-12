package config

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestRunConfigRemoteEffectiveKind(t *testing.T) {
	cases := []struct {
		name string
		rc   RunConfig
		want string
	}{
		{
			name: "explicit go-remote",
			rc:   RunConfig{Kind: "go-remote"},
			want: "go-remote",
		},
		{
			name: "explicit go-remote mixed case and whitespace",
			rc:   RunConfig{Kind: "  GO-REMOTE  "},
			want: "go-remote",
		},
		{
			name: "inferred from Mode remote",
			rc:   RunConfig{Mode: "remote"},
			want: "go-remote",
		},
		{
			name: "inferred from Mode REMOTE case-insensitive",
			rc:   RunConfig{Mode: " REMOTE "},
			want: "go-remote",
		},
		{
			name: "inferred from RemoteAddr",
			rc:   RunConfig{Mode: "debug", RemoteAddr: "127.0.0.1:2345"},
			want: "go-remote",
		},
		{
			name: "whitespace-only RemoteAddr falls back to go-run",
			rc:   RunConfig{RemoteAddr: "   "},
			want: "go-run",
		},
		{
			name: "explicit go-run takes precedence over leftover RemoteAddr",
			rc:   RunConfig{Kind: "go-run", RemoteAddr: "127.0.0.1:2345"},
			want: "go-run",
		},
		{
			name: "legacy test mode unaffected",
			rc:   RunConfig{Mode: "test"},
			want: "go-test",
		},
		{
			name: "command config unaffected",
			rc:   RunConfig{Command: "make"},
			want: "command",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rc.EffectiveKind(); got != tc.want {
				t.Fatalf("EffectiveKind() = %q, want %q (rc=%+v)", got, tc.want, tc.rc)
			}
		})
	}
}

func TestRunConfigRemoteShellCommand(t *testing.T) {
	cases := []struct {
		name string
		rc   RunConfig
		want string
	}{
		{
			name: "explicit addr",
			rc:   RunConfig{Kind: "go-remote", RemoteAddr: "127.0.0.1:2345"},
			want: "dlv connect 127.0.0.1:2345",
		},
		{
			name: "default addr when empty",
			rc:   RunConfig{Kind: "go-remote"},
			want: "dlv connect 127.0.0.1:2345",
		},
		{
			name: "inferred via RemoteAddr with env",
			rc:   RunConfig{RemoteAddr: "10.0.0.8:40000", Env: "DLV_LOG=1"},
			want: "DLV_LOG=1 dlv connect 10.0.0.8:40000",
		},
		{
			name: "ipv6 addr is shell quoted",
			rc:   RunConfig{Kind: "go-remote", RemoteAddr: "[::1]:2345"},
			want: `dlv connect "[::1]:2345"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rc.ShellCommand(); got != tc.want {
				t.Fatalf("ShellCommand() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseAndFormatSubstitutePaths(t *testing.T) {
	if got := ParseSubstitutePaths(""); got != nil {
		t.Fatalf("ParseSubstitutePaths(empty) = %+v, want nil", got)
	}
	if got := ParseSubstitutePaths("   \n ; \t "); got != nil {
		t.Fatalf("ParseSubstitutePaths(whitespace) = %+v, want nil", got)
	}
	if got := ParseSubstitutePaths("missing-equals; =no-from; no-to="); got != nil {
		t.Fatalf("ParseSubstitutePaths(invalid) = %+v, want nil", got)
	}

	want := []DebugPathMapping{
		{From: "/Users/dev/repo", To: "/app"},
		{From: "/Users/dev/my lib", To: "/go/src/my lib"},
		{From: `C:\work\svc`, To: "/srv/svc"},
	}

	// Semicolon-separated input
	semi := "/Users/dev/repo=/app; /Users/dev/my lib = /go/src/my lib ; C:\\work\\svc=/srv/svc"
	if got := ParseSubstitutePaths(semi); !slices.Equal(got, want) {
		t.Fatalf("ParseSubstitutePaths(semi) = %+v, want %+v", got, want)
	}

	// Newline + CRLF + mixed separators + empty/invalid entries ignored
	mixed := "\n/Users/dev/repo=/app\r\n\n  /Users/dev/my lib=/go/src/my lib ; invalid ; C:\\work\\svc=/srv/svc\n"
	if got := ParseSubstitutePaths(mixed); !slices.Equal(got, want) {
		t.Fatalf("ParseSubstitutePaths(mixed) = %+v, want %+v", got, want)
	}

	// Round-trip reversibility through FormatSubstitutePaths -> ParseSubstitutePaths
	formatted := FormatSubstitutePaths(want)
	if formatted != `/Users/dev/repo=/app; /Users/dev/my lib=/go/src/my lib; C:\work\svc=/srv/svc` {
		t.Fatalf("FormatSubstitutePaths = %q", formatted)
	}
	if reparsed := ParseSubstitutePaths(formatted); !slices.Equal(reparsed, want) {
		t.Fatalf("ParseSubstitutePaths(FormatSubstitutePaths) = %+v, want %+v", reparsed, want)
	}
	if reformatted := FormatSubstitutePaths(ParseSubstitutePaths(formatted)); reformatted != formatted {
		t.Fatalf("FormatSubstitutePaths not idempotent: %q vs %q", reformatted, formatted)
	}

	// Empty and incomplete mappings are omitted by FormatSubstitutePaths
	if got := FormatSubstitutePaths(nil); got != "" {
		t.Fatalf("FormatSubstitutePaths(nil) = %q, want empty", got)
	}
	if got := FormatSubstitutePaths([]DebugPathMapping{
		{From: "", To: "/app"},
		{From: "/local", To: ""},
		{From: " /ok ", To: " /remote "},
	}); got != "/ok=/remote" {
		t.Fatalf("FormatSubstitutePaths(partial) = %q, want /ok=/remote", got)
	}
}

func TestRunConfigRemoteJSONRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ws := t.TempDir()

	hideTrue := true
	hideFalse := false
	want := RunConfigStore{
		Active: "Docker Delve",
		Configs: []RunConfig{
			{
				Name:       "Docker Delve",
				Kind:       "go-remote",
				Mode:       "remote",
				RemoteAddr: "127.0.0.1:2345",
				SubstitutePath: []DebugPathMapping{
					{From: "/Users/dev/project", To: "/workspace"},
					{From: "/Users/dev/vendor", To: "/go/pkg/mod"},
				},
				HideSystemGoroutines: &hideTrue,
			},
			{
				Name:                 "Staging Delve (show runtime)",
				Kind:                 "go-remote",
				RemoteAddr:           "10.20.30.40:40000",
				HideSystemGoroutines: &hideFalse,
			},
			{
				Name:       "Minimal Remote",
				Kind:       "go-remote",
				RemoteAddr: "localhost:2345",
			},
			{
				Name:    "Local Main",
				Kind:    "go-run",
				Mode:    "debug",
				Package: "./cmd/app",
			},
		},
	}

	if err := SaveRunConfigs(ws, want); err != nil {
		t.Fatalf("SaveRunConfigs: %v", err)
	}

	// Verify omitempty keeps JSON clean for local configs and nil pointer fields.
	raw, err := os.ReadFile(runConfigPath(ws))
	if err != nil {
		t.Fatalf("ReadFile(runConfigPath): %v", err)
	}
	if !strings.Contains(string(raw), `"remote_addr": "127.0.0.1:2345"`) ||
		!strings.Contains(string(raw), `"substitute_path"`) ||
		!strings.Contains(string(raw), `"hide_system_goroutines": true`) ||
		!strings.Contains(string(raw), `"hide_system_goroutines": false`) {
		t.Fatalf("unexpected serialized JSON:\n%s", string(raw))
	}

	got := LoadRunConfigs(ws)
	if got.Active != want.Active {
		t.Fatalf("Active = %q, want %q", got.Active, want.Active)
	}
	if len(got.Configs) != len(want.Configs) {
		t.Fatalf("len(Configs) = %d, want %d", len(got.Configs), len(want.Configs))
	}

	c0 := got.Configs[0]
	if c0.EffectiveKind() != "go-remote" || c0.RemoteAddr != "127.0.0.1:2345" ||
		!slices.Equal(c0.SubstitutePath, want.Configs[0].SubstitutePath) ||
		c0.HideSystemGoroutines == nil || !*c0.HideSystemGoroutines {
		t.Fatalf("config[0] mismatch: %+v", c0)
	}

	c1 := got.Configs[1]
	if c1.EffectiveKind() != "go-remote" || c1.RemoteAddr != "10.20.30.40:40000" ||
		len(c1.SubstitutePath) != 0 ||
		c1.HideSystemGoroutines == nil || *c1.HideSystemGoroutines {
		t.Fatalf("config[1] mismatch: %+v", c1)
	}

	c2 := got.Configs[2]
	if c2.EffectiveKind() != "go-remote" || c2.RemoteAddr != "localhost:2345" ||
		c2.HideSystemGoroutines != nil {
		t.Fatalf("config[2] mismatch: %+v", c2)
	}

	c3 := got.Configs[3]
	if c3.EffectiveKind() != "go-run" || c3.RemoteAddr != "" ||
		len(c3.SubstitutePath) != 0 || c3.HideSystemGoroutines != nil {
		t.Fatalf("config[3] mismatch: %+v", c3)
	}
}
