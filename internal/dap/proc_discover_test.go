package dap

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseUnixPSArgsOutputMacOSLongNamesAndSpaces(t *testing.T) {
	// Create a real spaced workspace and binary on disk to exercise the fast
	// os.Stat prefix probe alongside synthetic macOS .app and long Linux -ww lines.
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "My Project", "harbor")
	binDir := filepath.Join(wsDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spacedBin := filepath.Join(binDir, "my server")
	if err := os.WriteFile(spacedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	longFlagTail := "--config=" + strings.Repeat("segment/", 14) + "production-service-config.yaml --listen=:8080"
	raw := strings.Join([]string{
		"    1     0 /sbin/launchd",
		"   42     2 [kworker/0:1]",
		"  500   100 -zsh",
		" 9000   100 /Applications/Gode.app/Contents/MacOS/gode",
		" 9001  9000 ps -ww -axo pid=,ppid=,args=",
		" 1100     1 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome --type=renderer --lang=en-US",
		" 1101     1 /Applications/Google Chrome.app/Contents/Frameworks/Google Chrome Helper (Renderer).app/Contents/MacOS/Google Chrome Helper (Renderer) --type=renderer",
		" 1102     1 /Applications/Visual Studio Code.app/Contents/MacOS/Electron " + wsDir,
		" 1200     1 /opt/services/super-long-microservice-daemon " + longFlagTail,
		" 1300     1 /Users/foo/My Project/bin/server -port 8080",
		fmt.Sprintf(" 1400     1 %s -port 9090", spacedBin),
	}, "\n")

	got := parseUnixPSArgsOutput(raw, wsDir, 9000)
	byPID := make(map[int]ProcessInfo, len(got))
	for _, p := range got {
		byPID[p.PID] = p
	}

	for _, excluded := range []int{1, 42, 500, 9000, 9001} {
		if _, found := byPID[excluded]; found {
			t.Fatalf("PID %d should have been excluded, got %+v", excluded, byPID[excluded])
		}
	}

	// macOS .app bundles with spaces must preserve full executable basename.
	if p := byPID[1100]; p.Name != "Google Chrome" || p.InWorkspace || p.IsGo {
		t.Fatalf("PID 1100 (Google Chrome) = %+v, want Name='Google Chrome', InWorkspace=false, IsGo=false", p)
	}
	if p := byPID[1101]; p.Name != "Google Chrome Helper (Renderer)" || p.InWorkspace || p.IsGo {
		t.Fatalf("PID 1101 (Chrome Helper) = %+v, want Name='Google Chrome Helper (Renderer)'", p)
	}
	// Passing workspaceDir as an argument to VS Code Electron must NOT mark Electron InWorkspace.
	if p := byPID[1102]; p.Name != "Electron" || p.InWorkspace {
		t.Fatalf("PID 1102 (Electron with wsDir arg) = %+v, want Name='Electron', InWorkspace=false", p)
	}

	// >16-char process name & >80-column Linux `-ww` command line must not be truncated.
	if p := byPID[1200]; p.Name != "super-long-microservice-daemon" || !strings.Contains(p.Cmdline, "production-service-config.yaml --listen=:8080") {
		t.Fatalf("PID 1200 (long name + >80-col args) = %+v", p)
	}

	// Off-disk spaced directory path extracts full binary name cleanly.
	if p := byPID[1300]; p.Name != "server" || p.InWorkspace {
		t.Fatalf("PID 1300 (off-disk spaced path) = %+v, want Name='server', InWorkspace=false", p)
	}

	// On-disk spaced executable name inside spaced workspace resolves via os.Stat.
	if p := byPID[1400]; p.Name != "my server" || !p.InWorkspace || !p.IsGo {
		t.Fatalf("PID 1400 (on-disk spaced binary in workspace) = %+v, want Name='my server', InWorkspace=true, IsGo=true", p)
	}
}

func TestParseUnixPSOutputDoesNotUseTruncatedLinuxComm(t *testing.T) {
	// Even when legacy `pid=,ppid=,comm=,args=` output has Linux 15-char comm
	// truncation, Name must come from the untruncated executable path in args.
	raw := " 2200     1 super-long-serv /opt/bin/super-long-service-daemon --serve\n"
	got := parseUnixPSOutput(raw, "/workspace/other", 9999)
	if len(got) != 1 {
		t.Fatalf("expected 1 process, got %+v", got)
	}
	if got[0].Name != "super-long-service-daemon" {
		t.Fatalf("Name = %q, want untruncated 'super-long-service-daemon'", got[0].Name)
	}
}

func TestProcessDiscoveryInWorkspaceRejectsFlagFalsePositives(t *testing.T) {
	wsDir := "/workspace/harbor"
	raw := strings.Join([]string{
		// Must NOT match InWorkspace (workspace path only appears in flags/prompts/unrelated tools):
		` 2001     1 claude --append-system-prompt "/workspace/harbor"`,
		` 2002     1 claude --append-system-prompt "You are working inside /workspace/harbor/cmd/server"`,
		` 2003     1 /usr/local/bin/rg --glob *.go /workspace/harbor`,
		` 2004     1 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome --user-data-dir=/workspace/harbor/.chrome`,
		` 2005     1 /usr/local/bin/harbor --daemon`,
		` 2006     1 python3 -c "print('/workspace/harbor')"`,
		` 2007     1 node --eval "console.log('/workspace/harbor')"`,
		` 2008     1 /workspace/harbor-other/bin/server --port=8080`,
		// Must match InWorkspace:
		` 3001     1 /workspace/harbor/bin/api --port=8080`,
		` 3002     1 /var/folders/aa/go-build999/b001/exe/harbor`,
		` 3003     1 /tmp/go-build456/b001/harbor.test -test.v`,
		` 3004     1 /usr/local/go/bin/go run /workspace/harbor/cmd/api`,
	}, "\n")

	got := parseUnixPSArgsOutput(raw, wsDir, 9999)
	byPID := make(map[int]ProcessInfo, len(got))
	for _, p := range got {
		byPID[p.PID] = p
	}

	for _, pid := range []int{2001, 2002, 2003, 2004, 2005, 2006, 2007, 2008} {
		p, ok := byPID[pid]
		if !ok {
			t.Fatalf("PID %d unexpectedly excluded", pid)
		}
		if p.InWorkspace {
			t.Fatalf("PID %d (%s) falsely matched InWorkspace=true: %+v", pid, p.Cmdline, p)
		}
	}

	for _, pid := range []int{3001, 3002, 3003, 3004} {
		p, ok := byPID[pid]
		if !ok {
			t.Fatalf("PID %d unexpectedly excluded", pid)
		}
		if !p.InWorkspace {
			t.Fatalf("PID %d (%s) expected InWorkspace=true, got false: %+v", pid, p.Cmdline, p)
		}
	}
	for _, pid := range []int{3001, 3002, 3003} {
		if !byPID[pid].IsGo {
			t.Fatalf("PID %d expected IsGo=true: %+v", pid, byPID[pid])
		}
	}

	// Windows JSON must also reject arbitrary flag mentions like claude --append-system-prompt.
	winRaw := `[{"ProcessId":4100,"ParentProcessId":100,"Name":"claude.exe","CommandLine":"claude.exe --append-system-prompt \"C:\\workspace\\harbor\""}]`
	winGot := parseWindowsProcessJSON(winRaw, `C:\workspace\harbor`, 9999)
	if len(winGot) != 1 || winGot[0].InWorkspace {
		t.Fatalf("Windows claude with workspace flag should be InWorkspace=false, got %+v", winGot)
	}
}

func TestProcessDiscoverySymlinkWorkspaceAndGoTargets(t *testing.T) {
	base := t.TempDir()
	realWS := filepath.Join(base, "real-repo")
	if err := os.MkdirAll(filepath.Join(realWS, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realWS, "cmd", "worker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWS, "go.mod"), []byte("module example.com/harbor-core\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(realWS, "bin", "srv")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkWS := filepath.Join(base, "link-repo")
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resolvedWS, err := filepath.EvalSymlinks(realWS)
	if err != nil {
		t.Fatal(err)
	}

	raw := strings.Join([]string{
		fmt.Sprintf(" 5001     1 %s --serve", filepath.Join(resolvedWS, "bin", "srv")),
		fmt.Sprintf(" 5002     1 %s --serve", filepath.Join(linkWS, "bin", "srv")),
		" 5003     1 /tmp/go-build123/b001/exe/worker --queue=default",
		" 5004     1 /tmp/go-build456/b001/harbor-core.test -test.v",
		" 5005     1 /tmp/go-build789/b001/exe/unrelated-svc",
	}, "\n")

	// Query with symlinked workspaceDir: resolved binary, cmd/worker, and go.mod module test binary match.
	got := parseUnixPSArgsOutput(raw, linkWS, 9999)
	byPID := make(map[int]ProcessInfo, len(got))
	for _, p := range got {
		byPID[p.PID] = p
	}
	for _, pid := range []int{5001, 5002, 5003, 5004} {
		if !byPID[pid].InWorkspace || !byPID[pid].IsGo {
			t.Fatalf("PID %d expected InWorkspace=true, IsGo=true; got %+v", pid, byPID[pid])
		}
	}
	if byPID[5005].InWorkspace || !byPID[5005].IsGo {
		t.Fatalf("PID 5005 expected InWorkspace=false, IsGo=true; got %+v", byPID[5005])
	}

	// Query with canonical resolved workspaceDir: symlinked binary path also matches.
	gotCanonical := parseUnixPSArgsOutput(raw, resolvedWS, 9999)
	byPIDCanon := make(map[int]ProcessInfo, len(gotCanonical))
	for _, p := range gotCanonical {
		byPIDCanon[p.PID] = p
	}
	if !byPIDCanon[5002].InWorkspace || !byPIDCanon[5002].IsGo {
		t.Fatalf("PID 5002 (symlinked exec under canonical workspaceDir) = %+v, want InWorkspace=true, IsGo=true", byPIDCanon[5002])
	}
}
