package mcpconfig

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

func TestPatchJSONPreservesInt64RejectsDuplicatesAndZeroDiffNoWrite(t *testing.T) {
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	cfgPath := filepath.Join(dir, "claude.json")

	orig := `{
  "other": 9007199254740993,
  "nested": {
    "big": 9007199254740995,
    "keep": true
  },
  "mcpServers": {
    "idea": {
      "type": "sse",
      "url": "http://127.0.0.1:64342/sse?a=1&b=2"
    },
    "stale": {
      "command": "/old/bin"
    }
  }
}
`
	if err := os.WriteFile(cfgPath, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}

	// 1. Multi-entry upsert + remove in ONE atomic commit.
	verBefore, err := ReadFileVersion(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := PatchJSONMCPFile(cfgPath, []JSONServerOp{
		{Name: "devops", Entry: map[string]any{"type": "http", "url": "https://devops.example/mcp?x=1&y=2"}},
		{Name: "stale", Remove: true},
	}, PatchOptions{
		ExpectedVersion: &verBefore,
		BackupDir:       backupDir,
	})
	if err != nil {
		t.Fatalf("PatchJSONMCPFile: %v", err)
	}
	if !res.Changed || res.Backup == nil || !res.Backup.ExistedBefore {
		t.Fatalf("expected changed=true with backup, got %+v", res)
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	str := string(data)
	for _, want := range []string{
		"9007199254740993",
		"9007199254740995",
		`"idea"`,
		"http://127.0.0.1:64342/sse?a=1&b=2",
		"https://devops.example/mcp?x=1&y=2",
	} {
		if !strings.Contains(str, want) {
			t.Fatalf("patched JSON missing %q:\n%s", want, str)
		}
	}
	if strings.Contains(str, `"stale"`) {
		t.Fatalf("patched JSON did not remove stale:\n%s", str)
	}

	// Windows keeps only a read-only bit, so there is no mode to compare there.
	posixPerms := runtime.GOOS != "windows"
	// Verify permissions preserved (0640) and backup directory/file secured (0700 / 0600).
	info, _ := os.Stat(cfgPath)
	if posixPerms && info.Mode().Perm() != 0o640 {
		t.Errorf("file perm = %o, want 0640", info.Mode().Perm())
	}
	bDirInfo, _ := os.Stat(backupDir)
	if posixPerms && bDirInfo.Mode().Perm() != 0o700 {
		t.Errorf("backup dir perm = %o, want 0700", bDirInfo.Mode().Perm())
	}
	bFileInfo, _ := os.Stat(res.Backup.BackupPath)
	if posixPerms && bFileInfo.Mode().Perm() != 0o600 {
		t.Errorf("backup file perm = %o, want 0600", bFileInfo.Mode().Perm())
	}

	// 2. Zero-diff produces NO write, NO timestamp change, NO new backup.
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(cfgPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	backupsBefore, _ := os.ReadDir(backupDir)

	res2, err := PatchJSONMCPFile(cfgPath, []JSONServerOp{
		{Name: "devops", Entry: map[string]any{"type": "http", "url": "https://devops.example/mcp?x=1&y=2"}},
	}, PatchOptions{BackupDir: backupDir})
	if err != nil {
		t.Fatalf("zero-diff PatchJSONMCPFile: %v", err)
	}
	if res2.Changed || res2.Backup != nil {
		t.Fatalf("expected zero-diff Changed=false Backup=nil, got %+v", res2)
	}
	infoAfter, _ := os.Stat(cfgPath)
	if !infoAfter.ModTime().Equal(oldTime) {
		t.Fatalf("zero-diff modified file mtime: got %v, want %v", infoAfter.ModTime(), oldTime)
	}
	backupsAfter, _ := os.ReadDir(backupDir)
	if len(backupsAfter) != len(backupsBefore) {
		t.Fatalf("zero-diff wrote extra backup: before=%d after=%d", len(backupsBefore), len(backupsAfter))
	}

	// 3. Optimistic lock failure when ExpectedVersion is stale.
	if _, err := PatchJSONMCPFile(cfgPath, []JSONServerOp{
		{Name: "newone", Entry: map[string]any{"url": "https://x.example/mcp"}},
	}, PatchOptions{ExpectedVersion: &verBefore}); !errors.Is(err, ErrFileModifiedExternally) {
		t.Fatalf("expected ErrFileModifiedExternally, got %v", err)
	}
}

func TestPatchJSONRejectsDuplicateKeysAndTrailingContent(t *testing.T) {
	dir := t.TempDir()

	// Duplicate key inside nested mcpServers.
	dupPath := filepath.Join(dir, "dup.json")
	dupBody := `{"mcpServers": {"a": {"url": "https://1.example"}, "a": {"url": "https://2.example"}}}`
	if err := os.WriteFile(dupPath, []byte(dupBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchJSONMCPFile(dupPath, []JSONServerOp{
		{Name: "b", Entry: map[string]any{"url": "https://b.example"}},
	}, PatchOptions{}); !errors.Is(err, ErrDuplicateJSONKey) {
		t.Fatalf("expected ErrDuplicateJSONKey, got %v", err)
	}
	after, _ := os.ReadFile(dupPath)
	if string(after) != dupBody {
		t.Fatalf("duplicate-key file was modified on error")
	}

	// Trailing garbage tokens.
	trailPath := filepath.Join(dir, "trail.json")
	trailBody := `{"mcpServers": {}} {"extra": true}`
	if err := os.WriteFile(trailPath, []byte(trailBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchJSONMCPFile(trailPath, []JSONServerOp{
		{Name: "b", Entry: map[string]any{"url": "https://b.example"}},
	}, PatchOptions{}); !errors.Is(err, ErrTrailingJSONContent) {
		t.Fatalf("expected ErrTrailingJSONContent, got %v", err)
	}
}

func TestPatchCodexTOMLFormsPreservationAndEdgeCases(t *testing.T) {
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")

	// Case 1: Single-quoted table header + enabled=false + comments + http_headers subtable + CRLF.
	p1 := filepath.Join(dir, "single_quoted.toml")
	orig1 := "# User Codex Config\r\nmodel = \"gpt-5\"\r\n\r\n# Keep gode disabled until ready\r\n[mcp_servers.'gode']\r\nenabled = false # user disabled\r\nstartup_timeout_sec = 45\r\nurl = 'http://127.0.0.1:9999/mcp' # old url\r\n\r\n[mcp_servers.'gode'.http_headers]\r\nX-Custom = \"${CUSTOM_HDR}\"\r\n\r\n[mcp_servers.sibling]\r\ncommand = \"npx\"\r\nargs = [\r\n  \"-y\",\r\n  \"--note=#not-a-comment\",\r\n]\r\n"
	if err := os.WriteFile(p1, []byte(orig1), 0o644); err != nil {
		t.Fatal(err)
	}

	res1, err := PatchCodexTOMLFile(p1, []TOMLServerOp{{
		Name:      "gode",
		SetFields: map[string]any{"url": "http://127.0.0.1:64345/mcp"},
		DelFields: []string{"command", "args"},
	}}, PatchOptions{BackupDir: backupDir})
	if err != nil {
		t.Fatalf("PatchCodexTOMLFile single-quoted: %v", err)
	}
	if !res1.Changed {
		t.Fatalf("expected Changed=true")
	}
	got1Bytes, _ := os.ReadFile(p1)
	got1 := string(got1Bytes)
	for _, keep := range []string{
		"# User Codex Config",
		"# Keep gode disabled until ready",
		"[mcp_servers.'gode']",
		"enabled = false # user disabled",
		"startup_timeout_sec = 45",
		`url = "http://127.0.0.1:64345/mcp" # old url`,
		"[mcp_servers.'gode'.http_headers]",
		`X-Custom = "${CUSTOM_HDR}"`,
		"--note=#not-a-comment",
	} {
		if !strings.Contains(got1, keep) {
			t.Fatalf("patched TOML missing %q:\n%s", keep, got1)
		}
	}

	// Zero-diff second call does not change mtime or write backup.
	oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	_ = os.Chtimes(p1, oldTime, oldTime)
	res1Again, err := PatchCodexTOMLFile(p1, []TOMLServerOp{{
		Name:      "gode",
		SetFields: map[string]any{"url": "http://127.0.0.1:64345/mcp"},
		DelFields: []string{"command", "args"},
	}}, PatchOptions{BackupDir: backupDir})
	if err != nil {
		t.Fatalf("second TOML patch: %v", err)
	}
	if res1Again.Changed || res1Again.Backup != nil {
		t.Fatalf("expected zero-diff on second TOML patch, got %+v", res1Again)
	}
	info1, _ := os.Stat(p1)
	if !info1.ModTime().Equal(oldTime) {
		t.Fatalf("zero-diff TOML modified mtime")
	}

	// Case 2: Dotted keys at root (including updating url AND adding url when only enabled=false exists).
	p2 := filepath.Join(dir, "dotted.toml")
	orig2 := "# Top comment\nmodel = \"gpt-5\"\nmcp_servers.gode.enabled = false\nmcp_servers.gode.url = 'http://old.invalid'\nmcp_servers.other.url = 'https://other.example/mcp'\n"
	if err := os.WriteFile(p2, []byte(orig2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchCodexTOMLFile(p2, []TOMLServerOp{{
		Name:      "gode",
		SetFields: map[string]any{"url": "http://127.0.0.1:64345/mcp"},
	}}, PatchOptions{}); err != nil {
		t.Fatalf("PatchCodexTOMLFile dotted: %v", err)
	}
	got2Bytes, _ := os.ReadFile(p2)
	var doc2 map[string]any
	if err := toml.Unmarshal(got2Bytes, &doc2); err != nil {
		t.Fatalf("unmarshal patched dotted TOML: %v\n%s", err, string(got2Bytes))
	}
	gode2 := doc2["mcp_servers"].(map[string]any)["gode"].(map[string]any)
	if gode2["url"] != "http://127.0.0.1:64345/mcp" || gode2["enabled"] != false {
		t.Fatalf("unexpected dotted gode entry: %+v", gode2)
	}
	other2 := doc2["mcp_servers"].(map[string]any)["other"].(map[string]any)
	if other2["url"] != "https://other.example/mcp" {
		t.Fatalf("sibling dotted entry corrupted: %+v", other2)
	}

	// Case 3: Dotted key with ONLY enabled=false -> adding url inserts dotted key (valid TOML 1.0!).
	p3 := filepath.Join(dir, "dotted_add.toml")
	if err := os.WriteFile(p3, []byte("mcp_servers.gode.enabled = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchCodexTOMLFile(p3, []TOMLServerOp{{
		Name:      "gode",
		SetFields: map[string]any{"url": "http://127.0.0.1:64345/mcp"},
	}}, PatchOptions{}); err != nil {
		t.Fatalf("PatchCodexTOMLFile dotted add: %v", err)
	}
	got3, _ := os.ReadFile(p3)
	var doc3 map[string]any
	if err := toml.Unmarshal(got3, &doc3); err != nil {
		t.Fatalf("invalid TOML after dotted add: %v\n%s", err, string(got3))
	}
	gode3 := doc3["mcp_servers"].(map[string]any)["gode"].(map[string]any)
	if gode3["url"] != "http://127.0.0.1:64345/mcp" || gode3["enabled"] != false {
		t.Fatalf("unexpected dotted_add gode: %+v", gode3)
	}

	// Case 4: Inline table mcp_servers = { gode = { ... } } rejected with ErrUnsupportedTOMLSyntax without touching disk.
	p4 := filepath.Join(dir, "inline.toml")
	orig4 := "mcp_servers = { gode = { url = \"http://old\" } }\n"
	if err := os.WriteFile(p4, []byte(orig4), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchCodexTOMLFile(p4, []TOMLServerOp{{
		Name:      "gode",
		SetFields: map[string]any{"url": "http://127.0.0.1:64345/mcp"},
	}}, PatchOptions{}); !errors.Is(err, ErrUnsupportedTOMLSyntax) {
		t.Fatalf("expected ErrUnsupportedTOMLSyntax, got %v", err)
	}
	after4, _ := os.ReadFile(p4)
	if string(after4) != orig4 {
		t.Fatalf("inline TOML file was modified on error")
	}

	// Case 5: Malformed TOML rejected without touching disk.
	p5 := filepath.Join(dir, "bad.toml")
	orig5 := "[mcp_servers.gode\nurl = \"oops\"\n"
	if err := os.WriteFile(p5, []byte(orig5), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchCodexTOMLFile(p5, []TOMLServerOp{{
		Name:      "gode",
		SetFields: map[string]any{"url": "http://127.0.0.1:64345/mcp"},
	}}, PatchOptions{}); !errors.Is(err, ErrMalformedTOML) {
		t.Fatalf("expected ErrMalformedTOML, got %v", err)
	}

	// Case 6: Managed ServerSpec with spaces & empty arg round-trips cleanly and preserves enabled=false.
	p6 := filepath.Join(dir, "managed.toml")
	if err := os.WriteFile(p6, []byte("[mcp_servers.tools]\nenabled = false\nurl = \"https://old.example/mcp\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdioSpec := ServerSpec{
		Name:      "tools",
		Transport: TransportStdio,
		Command:   "/usr/local/bin/my mcp",
		Args:      []string{"--label", "hello world", ""},
		Env:       map[string]string{"API_TOKEN": "${API_TOKEN}", "MODE": "strict"},
	}
	if _, err := PatchCodexTOMLFile(p6, []TOMLServerOp{{Name: "tools", Spec: &stdioSpec}}, PatchOptions{}); err != nil {
		t.Fatalf("PatchCodexTOMLFile stdio spec: %v", err)
	}
	got6, _ := os.ReadFile(p6)
	var doc6 map[string]any
	if err := toml.Unmarshal(got6, &doc6); err != nil {
		t.Fatalf("unmarshal managed TOML: %v\n%s", err, string(got6))
	}
	t6 := doc6["mcp_servers"].(map[string]any)["tools"].(map[string]any)
	if t6["enabled"] != false {
		t.Fatalf("lost enabled=false during stdio spec update: %+v", t6)
	}
	if _, hasURL := t6["url"]; hasURL {
		t.Fatalf("old url was not cleared when switching to stdio: %+v", t6)
	}
	args6 := t6["args"].([]any)
	if len(args6) != 3 || args6[0] != "--label" || args6[1] != "hello world" || args6[2] != "" {
		t.Fatalf("args did not round-trip spaces and empty string: %#v", args6)
	}
}

func TestSymlinkOutOfBoundsAndConcurrentPatches(t *testing.T) {
	allowed := t.TempDir()
	outside := t.TempDir()

	outsideFile := filepath.Join(outside, "escape.json")
	if err := os.WriteFile(outsideFile, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(allowed, "link.json")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := PatchJSONMCPFile(linkPath, []JSONServerOp{
		{Name: "x", Entry: map[string]any{"url": "https://x.example"}},
	}, PatchOptions{AllowedRoots: []string{allowed}}); !errors.Is(err, ErrSymlinkOutOfBounds) {
		t.Fatalf("expected ErrSymlinkOutOfBounds, got %v", err)
	}

	// Concurrent serialization on the same physical file under -race.
	shared := filepath.Join(allowed, "shared.json")
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := "srv" + string(rune('a'+idx))
			if _, err := PatchJSONMCPFile(shared, []JSONServerOp{
				{Name: name, Entry: map[string]any{"url": "https://example.com/" + name}},
			}, PatchOptions{AllowedRoots: []string{allowed}}); err != nil {
				t.Errorf("concurrent patch %s: %v", name, err)
			}
		}(i)
	}
	wg.Wait()

	data, err := os.ReadFile(shared)
	if err != nil {
		t.Fatal(err)
	}
	root, err := decodeStrictJSONObject(data)
	if err != nil {
		t.Fatalf("decode after concurrent patches: %v", err)
	}
	servers := root["mcpServers"].(map[string]any)
	if len(servers) != 6 {
		t.Fatalf("expected 6 servers after concurrent patches, got %d", len(servers))
	}
}

func TestJSONFieldPreservingMergeAndDeepEqualNumberVsString(t *testing.T) {
	// P2-1: deepEqualJSON must NEVER treat json.Number("42") as equal to string "42".
	if deepEqualJSON(json.Number("42"), "42") {
		t.Fatalf(`deepEqualJSON(json.Number("42"), "42") = true, want false`)
	}
	if deepEqualJSON("42", json.Number("42")) {
		t.Fatalf(`deepEqualJSON("42", json.Number("42")) = true, want false`)
	}
	if !deepEqualJSON(json.Number("42"), json.Number("42")) {
		t.Fatalf(`deepEqualJSON(json.Number("42"), json.Number("42")) = false, want true`)
	}
	if !deepEqualJSON(json.Number("42"), 42) {
		t.Fatalf(`deepEqualJSON(json.Number("42"), 42) = false, want true`)
	}
	if deepEqualJSON(json.Number("true"), true) {
		t.Fatalf(`deepEqualJSON(json.Number("true"), true) = true, want false`)
	}

	// P0-3: JSON upsert merges managed keys while preserving unmodeled client-specific keys
	// (timeout, disabled, alwaysAllow) and explicitly deleting stale cross-transport keys.
	orig := []byte(`{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://old.example/mcp",
      "headers": { "Authorization": "Bearer ${OLD_TOK}" },
      "timeout": 30000,
      "disabled": false,
      "alwaysAllow": ["search", "list"]
    }
  }
}`)

	// 1. Update URL only -> timeout/disabled/alwaysAllow preserved, stale headers dropped via DeleteKeys.
	patched1, changed1, err := ComputePatchedJSON(orig, []JSONServerOp{{
		Name: "demo",
		Entry: map[string]any{
			"type": "http",
			"url":  "https://new.example/mcp",
		},
		MergeExisting: true,
		DeleteKeys:    []string{"args", "command", "env", "headers", "serverUrl"},
	}})
	if err != nil || !changed1 {
		t.Fatalf("ComputePatchedJSON URL update failed: changed=%v err=%v", changed1, err)
	}
	root1, err := decodeStrictJSONObject(patched1)
	if err != nil {
		t.Fatal(err)
	}
	demo1 := root1["mcpServers"].(map[string]any)["demo"].(map[string]any)
	if demo1["url"] != "https://new.example/mcp" || demo1["type"] != "http" {
		t.Fatalf("managed fields not updated: %+v", demo1)
	}
	if _, hasHdr := demo1["headers"]; hasHdr {
		t.Fatalf("deleted headers survived: %+v", demo1)
	}
	if !deepEqualJSON(demo1["timeout"], json.Number("30000")) || demo1["disabled"] != false {
		t.Fatalf("unmodeled client fields lost: %+v", demo1)
	}
	if aa, ok := demo1["alwaysAllow"].([]any); !ok || len(aa) != 2 {
		t.Fatalf("alwaysAllow lost: %+v", demo1)
	}

	// 2. Switch HTTP -> STDIO -> removes type/url/headers/serverUrl, preserves timeout/disabled/alwaysAllow.
	patched2, changed2, err := ComputePatchedJSON(patched1, []JSONServerOp{{
		Name: "demo",
		Entry: map[string]any{
			"command": "npx",
			"args":    []string{"-y", "@example/mcp"},
		},
		MergeExisting: true,
		DeleteKeys:    []string{"env", "headers", "serverUrl", "type", "url"},
	}})
	if err != nil || !changed2 {
		t.Fatalf("ComputePatchedJSON HTTP->STDIO failed: changed=%v err=%v", changed2, err)
	}
	root2, err := decodeStrictJSONObject(patched2)
	if err != nil {
		t.Fatal(err)
	}
	demo2 := root2["mcpServers"].(map[string]any)["demo"].(map[string]any)
	for _, stale := range []string{"type", "url", "headers", "serverUrl"} {
		if _, exists := demo2[stale]; exists {
			t.Fatalf("stale cross-transport key %q survived HTTP->STDIO switch: %+v", stale, demo2)
		}
	}
	if demo2["command"] != "npx" || !deepEqualJSON(demo2["timeout"], json.Number("30000")) || demo2["disabled"] != false {
		t.Fatalf("HTTP->STDIO result unexpected: %+v", demo2)
	}
}

func TestCodexTOMLP0_4FixesAndSSERejection(t *testing.T) {
	// 1. Unrelated multiline string with \n\n\n MUST NOT be corrupted on update OR deletion.
	origMultiline := "developer_instructions = \"\"\"line1\n\n\nline2\"\"\"\n\n[mcp_servers.old]\nurl = \"https://old.example/mcp\"\n\n[mcp_servers.keep]\nurl = \"https://keep.example/mcp\"\n"
	updated, changed, err := ComputePatchedCodexTOML([]byte(origMultiline), []TOMLServerOp{
		{Name: "old", Remove: true},
		{Name: "keep", Spec: &ServerSpec{Name: "keep", Transport: TransportHTTP, URL: "https://keep-v2.example/mcp"}},
	})
	if err != nil || !changed {
		t.Fatalf("ComputePatchedCodexTOML multiline failed: changed=%v err=%v", changed, err)
	}
	var doc1 map[string]any
	if err := toml.Unmarshal(updated, &doc1); err != nil {
		t.Fatalf("reparse multiline TOML failed: %v\n%s", err, string(updated))
	}
	if got := doc1["developer_instructions"]; got != "line1\n\n\nline2" {
		t.Fatalf("unrelated multiline string corrupted: got %q, want %q", got, "line1\n\n\nline2")
	}

	// 2. Strict TOML 1.0 basic-string escaping: \x07 (BEL), \x0b (VT), \x1b (ESC), \x7f (DEL)
	// must escape to \u0007 / \u000B / \u001B / \u007F (NEVER \a, \v, \xNN) and parse cleanly!
	ctrlArg := "bell:\x07|vt:\x0b|esc:\x1b|del:\x7f|tab:\t|nl:\n|quote:\"|slash:\\"
	escaped := formatTOMLString(ctrlArg)
	for _, forbidden := range []string{`\a`, `\v`, `\x`} {
		if strings.Contains(escaped, forbidden) {
			t.Fatalf("formatTOMLString emitted invalid TOML escape %q: %s", forbidden, escaped)
		}
	}
	for _, want := range []string{`\u0007`, `\u000B`, `\u001B`, `\u007F`} {
		if !strings.Contains(escaped, want) {
			t.Fatalf("formatTOMLString missing %q: %s", want, escaped)
		}
	}
	ctrlOut, ctrlChanged, err := ComputePatchedCodexTOML(nil, []TOMLServerOp{{
		Name: "ctrl",
		Spec: &ServerSpec{
			Name:      "ctrl",
			Transport: TransportStdio,
			Command:   "tool",
			Args:      []string{ctrlArg},
		},
	}})
	if err != nil || !ctrlChanged {
		t.Fatalf("ComputePatchedCodexTOML control chars failed: changed=%v err=%v", ctrlChanged, err)
	}
	var ctrlDoc map[string]any
	if err := toml.Unmarshal(ctrlOut, &ctrlDoc); err != nil {
		t.Fatalf("TOML with control chars failed to unmarshal: %v\n%s", err, string(ctrlOut))
	}
	ctrlArgs := ctrlDoc["mcp_servers"].(map[string]any)["ctrl"].(map[string]any)["args"].([]any)
	if len(ctrlArgs) != 1 || ctrlArgs[0] != ctrlArg {
		t.Fatalf("control char arg round-trip mismatch: got %q, want %q", ctrlArgs[0], ctrlArg)
	}

	// 3. Root-level dotted inline subtable (mcp_servers.foo.env = { REGION = "east" })
	// AND [mcp_servers]\nfoo.http_headers = { ... } update cleanly without duplicate keys!
	rootInline := "mcp_servers.foo.command = \"npx\"\nmcp_servers.foo.env = { REGION = \"east\" }\n"
	rootPatched, rootChanged, err := ComputePatchedCodexTOML([]byte(rootInline), []TOMLServerOp{{
		Name: "foo",
		Spec: &ServerSpec{
			Name:      "foo",
			Transport: TransportStdio,
			Command:   "npx",
			Env:       map[string]string{"REGION": "west", "MODE": "prod"},
		},
	}})
	if err != nil || !rootChanged {
		t.Fatalf("root-level dotted inline subtable update failed: changed=%v err=%v", rootChanged, err)
	}
	var rootDoc map[string]any
	if err := toml.Unmarshal(rootPatched, &rootDoc); err != nil {
		t.Fatalf("unmarshal updated root dotted inline subtable failed: %v\n%s", err, string(rootPatched))
	}
	fooEnv := rootDoc["mcp_servers"].(map[string]any)["foo"].(map[string]any)["env"].(map[string]any)
	if fooEnv["REGION"] != "west" || fooEnv["MODE"] != "prod" {
		t.Fatalf("root dotted inline env mismatch: %+v", fooEnv)
	}

	secInline := "[mcp_servers]\nfoo.url = \"https://old.example/mcp\"\nfoo.http_headers = { X-Old = \"1\" }\n"
	secPatched, secChanged, err := ComputePatchedCodexTOML([]byte(secInline), []TOMLServerOp{{
		Name: "foo",
		Spec: &ServerSpec{
			Name:      "foo",
			Transport: TransportHTTP,
			URL:       "https://new.example/mcp",
			Headers:   map[string]string{"X-New": "2"},
		},
	}})
	if err != nil || !secChanged {
		t.Fatalf("[mcp_servers] dotted inline subtable update failed: changed=%v err=%v", secChanged, err)
	}
	var secDoc map[string]any
	if err := toml.Unmarshal(secPatched, &secDoc); err != nil {
		t.Fatalf("unmarshal updated [mcp_servers] inline subtable failed: %v\n%s", err, string(secPatched))
	}
	fooHdrs := secDoc["mcp_servers"].(map[string]any)["foo"].(map[string]any)["http_headers"].(map[string]any)
	if fooHdrs["X-New"] != "2" || fooHdrs["X-Old"] != nil {
		t.Fatalf("[mcp_servers] inline http_headers mismatch: %+v", fooHdrs)
	}

	// 4. P2-2: Switching sse -> stdio (and sse -> http) removes stale `type = "sse"`.
	origSSE := "[mcp_servers.legacy]\ntype = \"sse\"\nurl = \"https://old.example/sse\"\nenabled = false\n"
	stdioFromSSE, chSSE, err := ComputePatchedCodexTOML([]byte(origSSE), []TOMLServerOp{{
		Name: "legacy",
		Spec: &ServerSpec{Name: "legacy", Transport: TransportStdio, Command: "mcp-bin"},
	}})
	if err != nil || !chSSE {
		t.Fatalf("sse -> stdio failed: changed=%v err=%v", chSSE, err)
	}
	var sseDoc map[string]any
	if err := toml.Unmarshal(stdioFromSSE, &sseDoc); err != nil {
		t.Fatalf("unmarshal sse->stdio failed: %v\n%s", err, string(stdioFromSSE))
	}
	legEntry := sseDoc["mcp_servers"].(map[string]any)["legacy"].(map[string]any)
	if _, hasType := legEntry["type"]; hasType {
		t.Fatalf("stale type = \"sse\" survived sse -> stdio switch:\n%s", string(stdioFromSSE))
	}
	if legEntry["command"] != "mcp-bin" || legEntry["enabled"] != false {
		t.Fatalf("unexpected sse->stdio entry: %+v", legEntry)
	}

	httpFromSSE, chHTTP, err := ComputePatchedCodexTOML([]byte(origSSE), []TOMLServerOp{{
		Name: "legacy",
		Spec: &ServerSpec{Name: "legacy", Transport: TransportHTTP, URL: "https://new.example/mcp"},
	}})
	if err != nil || !chHTTP {
		t.Fatalf("sse -> http failed: changed=%v err=%v", chHTTP, err)
	}
	var httpDoc map[string]any
	if err := toml.Unmarshal(httpFromSSE, &httpDoc); err != nil {
		t.Fatal(err)
	}
	if _, hasType := httpDoc["mcp_servers"].(map[string]any)["legacy"].(map[string]any)["type"]; hasType {
		t.Fatalf("stale type = \"sse\" survived sse -> http switch:\n%s", string(httpFromSSE))
	}

	// 5. Codex SSE upsert MUST be rejected by the engine with ErrUnsupportedTOMLSyntax (never silently converted to HTTP).
	if _, _, err := ComputePatchedCodexTOML(nil, []TOMLServerOp{{
		Name: "bad-sse",
		Spec: &ServerSpec{Name: "bad-sse", Transport: TransportSSE, URL: "https://sse.example/sse"},
	}}); !errors.Is(err, ErrUnsupportedTOMLSyntax) {
		t.Fatalf("expected ErrUnsupportedTOMLSyntax for Codex SSE, got %v", err)
	}

	// 6. No trailing newline file edited in place stays valid TOML.
	noNL := "model = \"gpt-5\"\n[mcp_servers.demo]\nurl = \"https://old.example/mcp\""
	noNLOut, noNLCh, err := ComputePatchedCodexTOML([]byte(noNL), []TOMLServerOp{{
		Name: "demo",
		Spec: &ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://new.example/mcp"},
	}})
	if err != nil || !noNLCh {
		t.Fatalf("no-trailing-newline patch failed: changed=%v err=%v", noNLCh, err)
	}
	var noNLDoc map[string]any
	if err := toml.Unmarshal(noNLOut, &noNLDoc); err != nil {
		t.Fatalf("unmarshal no-trailing-newline TOML failed: %v\n%s", err, string(noNLOut))
	}
	if noNLDoc["mcp_servers"].(map[string]any)["demo"].(map[string]any)["url"] != "https://new.example/mcp" {
		t.Fatalf("no-trailing-newline URL not updated: %+v", noNLDoc)
	}
}

func TestDanglingSymlinkEscapeRejected(t *testing.T) {
	allowed := t.TempDir()
	outside := t.TempDir()

	// Point symlink at a NON-EXISTENT file outside allowed root.
	danglingTarget := filepath.Join(outside, "not-yet-created.json")
	linkPath := filepath.Join(allowed, "dangling.json")
	if err := os.Symlink(danglingTarget, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := PatchJSONMCPFile(linkPath, []JSONServerOp{
		{Name: "x", Entry: map[string]any{"url": "https://x.example"}},
	}, PatchOptions{AllowedRoots: []string{allowed}}); !errors.Is(err, ErrSymlinkOutOfBounds) {
		t.Fatalf("expected ErrSymlinkOutOfBounds for dangling symlink escape, got %v", err)
	}
	if _, err := os.Stat(danglingTarget); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink target outside allowed root must not be created")
	}
}

func TestComputePatchedJSONHonorsMergeExistingFalseVsTrueAndFileSizeCap(t *testing.T) {
	orig := []byte(`{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://old.example/mcp",
      "timeout": 30000,
      "disabled": false,
      "alwaysAllow": ["search"]
    }
  }
}`)

	// 1. MergeExisting: false replaces the entry cleanly without preserving old unmodeled keys.
	replaced, changedRep, err := ComputePatchedJSON(orig, []JSONServerOp{{
		Name:          "demo",
		Entry:         map[string]any{"type": "http", "url": "https://new.example/mcp"},
		MergeExisting: false,
	}})
	if err != nil || !changedRep {
		t.Fatalf("ComputePatchedJSON(MergeExisting=false) failed: changed=%v err=%v", changedRep, err)
	}
	repRoot, err := decodeStrictJSONObject(replaced)
	if err != nil {
		t.Fatal(err)
	}
	repDemo := repRoot["mcpServers"].(map[string]any)["demo"].(map[string]any)
	if repDemo["url"] != "https://new.example/mcp" || repDemo["type"] != "http" {
		t.Fatalf("unexpected replaced entry: %+v", repDemo)
	}
	for _, dropped := range []string{"timeout", "disabled", "alwaysAllow"} {
		if _, exists := repDemo[dropped]; exists {
			t.Fatalf("MergeExisting=false kept unmodeled key %q: %+v", dropped, repDemo)
		}
	}

	// 2. MergeExisting: true preserves unmodeled keys.
	merged, changedMerge, err := ComputePatchedJSON(orig, []JSONServerOp{{
		Name:          "demo",
		Entry:         map[string]any{"type": "http", "url": "https://new.example/mcp"},
		MergeExisting: true,
	}})
	if err != nil || !changedMerge {
		t.Fatalf("ComputePatchedJSON(MergeExisting=true) failed: changed=%v err=%v", changedMerge, err)
	}
	mergeRoot, err := decodeStrictJSONObject(merged)
	if err != nil {
		t.Fatal(err)
	}
	mergeDemo := mergeRoot["mcpServers"].(map[string]any)["demo"].(map[string]any)
	if !deepEqualJSON(mergeDemo["timeout"], json.Number("30000")) || mergeDemo["disabled"] != false {
		t.Fatalf("MergeExisting=true dropped unmodeled keys: %+v", mergeDemo)
	}

	// 3. Oversized file (> 64 MiB) is rejected by ReadFileVersion and PatchJSONMCPFile.
	bigPath := filepath.Join(t.TempDir(), "oversized.json")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxMCPConfigFileBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if _, err := ReadFileVersion(bigPath); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("ReadFileVersion oversized = %v, want ErrFileTooLarge", err)
	}
	if _, err := PatchJSONMCPFile(bigPath, []JSONServerOp{{
		Name:  "demo",
		Entry: map[string]any{"url": "https://new.example/mcp"},
	}}, PatchOptions{}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("PatchJSONMCPFile oversized = %v, want ErrFileTooLarge", err)
	}
}
