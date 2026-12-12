package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/ipc"
	"gode/internal/lsp"
	"gode/internal/mcpserver"
)

func TestMCPWithGoplsAndIPCBridge(t *testing.T) {
	// Create a tiny valid Go module to exercise real gopls + IPC + MCP end-to-end.
	dir := t.TempDir()
	goMod := "module example.com/demo\n\ngo 1.22\n"
	mainGo := `package main

import "fmt"

type Greeter interface {
	Greet(name string) string
}

type EnglishGreeter struct{}

func (EnglishGreeter) Greet(name string) string {
	return "Hello, " + name
}

func main() {
	var g Greeter = EnglishGreeter{}
	fmt.Println(g.Greet("Gode"))
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(dir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := eng.StartLSP(ctx, lsp.GoplsConfig()); err != nil {
		if strings.Contains(err.Error(), "not found") {
			t.Skipf("skipping gopls integration test: %v", err)
		}
		t.Fatalf("StartLSP (gopls): %v", err)
	}

	// Start the Unix Socket IPC server (simulating a running GUI) and dial it.
	ipcSrv, err := ipc.Listen(dir, eng)
	if err != nil {
		t.Fatalf("ipc.Listen: %v", err)
	}
	defer ipcSrv.Close()

	ipcCli, err := ipc.Dial(dir)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer ipcCli.Close()

	// Connect an MCP client to the MCP server backed by the IPC proxy.
	srv := mcpserver.New(ipcCli)
	t1, t2 := mcp.NewInMemoryTransports()
	srvSession, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer srvSession.Close()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	cliSession, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	defer cliSession.Close()

	callTool := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cliSession.CallTool(ctx, &mcp.CallToolParams{
			Name:      name,
			Arguments: args,
		})
		if err != nil {
			t.Fatalf("CallTool(%s) transport error: %v", name, err)
		}
		var out strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				out.WriteString(tc.Text)
			}
		}
		if res.IsError {
			t.Fatalf("CallTool(%s) returned tool error: %s", name, out.String())
		}
		return out.String()
	}

	// 1. workspace_files
	filesText := callTool("workspace_files", nil)
	if !strings.Contains(filesText, "main.go") {
		t.Fatalf("expected main.go in workspace_files, got: %s", filesText)
	}

	// 2. editor_open & editor_read
	openText := callTool("editor_open", map[string]any{"path": "main.go", "line": 16, "col": 8})
	if !strings.Contains(openText, "Opened main.go") {
		t.Fatalf("unexpected editor_open result: %s", openText)
	}
	readText := callTool("editor_read", map[string]any{"path": "main.go", "start_line": 5, "end_line": 13})
	if !strings.Contains(readText, "EnglishGreeter") {
		t.Fatalf("unexpected editor_read result: %s", readText)
	}

	// 3. lsp_symbols
	symsText := callTool("lsp_symbols", map[string]any{"path": "main.go"})
	if !strings.Contains(symsText, "Greeter") || !strings.Contains(symsText, "EnglishGreeter") {
		t.Fatalf("expected Greeter & EnglishGreeter in lsp_symbols, got: %s", symsText)
	}

	// 4. lsp_hover on `Greeter` at line 5, col 6
	hoverText := callTool("lsp_hover", map[string]any{"path": "main.go", "line": 5, "col": 6})
	if !strings.Contains(hoverText, "interface") {
		t.Fatalf("expected interface info in lsp_hover, got: %s", hoverText)
	}

	// 5. lsp_implementations on `Greeter` at line 5, col 6 -> should find EnglishGreeter
	implText := callTool("lsp_implementations", map[string]any{"path": "main.go", "line": 5, "col": 6})
	if !strings.Contains(implText, "EnglishGreeter") {
		t.Fatalf("expected EnglishGreeter in lsp_implementations, got: %s", implText)
	}

	// 6. lsp_definition on `g.Greet` at line 17, col 16 -> should jump to Greeter or EnglishGreeter
	defText := callTool("lsp_definition", map[string]any{"path": "main.go", "line": 17, "col": 16})
	if !strings.Contains(defText, "main.go") {
		t.Fatalf("expected main.go in lsp_definition, got: %s", defText)
	}

	// 6b. SmartDefinitionAtOffset on `g.Greet` at line 17, col 16 -> must jump straight to concrete EnglishGreeter.Greet (line 11), NOT the interface (line 6)!
	mainDoc, err := eng.GetOrOpenDocument("main.go")
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	greetOffset := strings.Index(mainDoc.Buffer.String(), `g.Greet("Gode")`) + 2
	smartRes, err := eng.SmartDefinitionAtOffset(ctx, mainDoc, greetOffset)
	if err != nil {
		t.Fatalf("SmartDefinitionAtOffset: %v", err)
	}
	if smartRes.Direct == nil || !smartRes.ResolvedToImpl || smartRes.Direct.Line != 11 {
		t.Fatalf("expected direct jump to concrete impl on line 11, got: %+v (direct=%+v)", smartRes, smartRes.Direct)
	}

	// 7. debug_toggle_breakpoint & debug_list_breakpoints
	bpRes := callTool("debug_toggle_breakpoint", map[string]any{"path": "main.go", "line": 12, "condition": `name == "Gode"`})
	if !strings.Contains(bpRes, "added") {
		t.Fatalf("unexpected toggle_breakpoint result: %s", bpRes)
	}
	bpsText := callTool("debug_list_breakpoints", nil)
	if !strings.Contains(bpsText, `"source": "ai"`) || !strings.Contains(bpsText, `"line": 12`) {
		t.Fatalf("expected AI breakpoint at line 12, got: %s", bpsText)
	}

	// 8. editor_edit (introduce an undefined identifier) -> verify live gopls diagnostics!
	editRes := callTool("editor_edit", map[string]any{
		"path":     "main.go",
		"old_text": `g.Greet("Gode")`,
		"new_text": `g.Greet(undefinedVar)`,
	})
	if !strings.Contains(editRes, `"modified": true`) {
		t.Fatalf("expected modified=true after editor_edit, got: %s", editRes)
	}

	// Poll briefly for gopls async publishDiagnostics notification.
	deadline := time.Now().Add(8 * time.Second)
	var diagText string
	for time.Now().Before(deadline) {
		diagText = callTool("lsp_diagnostics", map[string]any{"path": "main.go"})
		if strings.Contains(diagText, "undefinedVar") {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !strings.Contains(diagText, "undefinedVar") {
		t.Fatalf("expected gopls diagnostic mentioning undefinedVar, got: %s", diagText)
	}

	// 9. editor_context should reflect GUI mode, active file, and breakpoint
	ctxText := callTool("editor_context", nil)
	if !strings.Contains(ctxText, `"mode": "gui"`) || !strings.Contains(ctxText, `"active_file": "main.go"`) {
		t.Fatalf("unexpected editor_context: %s", ctxText)
	}

	// 10. Phase 4 new MCP tools: workspace_search, git_status, plus live activity log recording
	searchText := callTool("workspace_search", map[string]any{"query": "EnglishGreeter", "file_mask": "*.go"})
	if !strings.Contains(searchText, "main.go") || !strings.Contains(searchText, "EnglishGreeter") {
		t.Fatalf("unexpected workspace_search result: %s", searchText)
	}
	gitText := callTool("git_status", nil)
	if !strings.Contains(gitText, `"IsRepo": false`) {
		t.Fatalf("unexpected git_status result: %s", gitText)
	}
	if logs := eng.MCPActivity(); len(logs) < 10 {
		t.Fatalf("expected MCP activity log to record calls, got %d", len(logs))
	}
}

func TestMCPDelveDebugAndGoTools(t *testing.T) {
	dir := t.TempDir()
	goMod := "module example.com/calc\n\ngo 1.22\n"
	calcGo := `package calc

func Add(a, b int) int {
	sum := a + b
	return sum
}
`
	calcTestGo := `package calc

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(19, 23); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}

func BenchmarkAdd(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = Add(i, i+1)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte(calcGo), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte(calcTestGo), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.New(dir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ipcSrv, err := ipc.Listen(dir, eng)
	if err != nil {
		t.Fatalf("ipc.Listen: %v", err)
	}
	defer ipcSrv.Close()

	ipcCli, err := ipc.Dial(dir)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer ipcCli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	srv := mcpserver.New(ipcCli)
	t1, t2 := mcp.NewInMemoryTransports()
	srvSession, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer srvSession.Close()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-debug-client", Version: "0.1.0"}, nil)
	cliSession, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	defer cliSession.Close()

	callTool := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cliSession.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool(%s) transport error: %v", name, err)
		}
		var out strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				out.WriteString(tc.Text)
			}
		}
		if res.IsError {
			t.Fatalf("CallTool(%s) returned tool error: %s", name, out.String())
		}
		return out.String()
	}

	// 1. go_test_run
	testOut := callTool("go_test_run", map[string]any{"package": "."})
	if !strings.Contains(testOut, `"passed": 1`) || !strings.Contains(testOut, `"TestAdd"`) {
		t.Fatalf("unexpected go_test_run output: %s", testOut)
	}

	// 2. go_profile (CPU benchmark pprof)
	profOut := callTool("go_profile", map[string]any{"kind": "cpu", "package": ".", "bench": "BenchmarkAdd", "bench_time": "200ms"})
	if !strings.Contains(profOut, `"kind": "cpu"`) {
		t.Fatalf("unexpected go_profile output: %s", profOut)
	}

	// 3. Real Delve DAP debugging via MCP + IPC!
	// Set breakpoint on line 5 (`return sum`) in calc.go
	callTool("debug_toggle_breakpoint", map[string]any{"path": "calc.go", "line": 5})

	if !hasDlvBinary() {
		t.Skip("skipping Delve DAP assertions: dlv not installed in PATH or GOPATH/bin")
	}

	// Launch `dlv dap` in test mode
	callTool("debug_launch", map[string]any{
		"mode":    "test",
		"program": ".",
		"args":    []string{"-test.run", "^TestAdd$"},
	})

	// Wait until Delve pauses on calc.go:5
	deadline := time.Now().Add(15 * time.Second)
	var dbgState string
	for time.Now().Before(deadline) {
		dbgState = callTool("debug_state", nil)
		if strings.Contains(dbgState, `"state": "paused"`) && strings.Contains(dbgState, `"current_line": 5`) {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !strings.Contains(dbgState, `"state": "paused"`) || !strings.Contains(dbgState, `"current_line": 5`) {
		t.Fatalf("expected debugger paused at calc.go:5, got: %s", dbgState)
	}
	if !strings.Contains(dbgState, `"name": "sum"`) || !strings.Contains(dbgState, `"value": "42"`) {
		t.Fatalf("expected local variable sum=42 in debug_state, got: %s", dbgState)
	}

	// Evaluate Go expression in paused frame
	evalOut := callTool("debug_eval", map[string]any{"expression": "a + b + 1"})
	if !strings.Contains(evalOut, `"result": "43"`) {
		t.Fatalf("expected eval result 43, got: %s", evalOut)
	}

	// Continue to finish cleanly
	callTool("debug_control", map[string]any{"action": "continue"})
}

func hasDlvBinary() bool {
	if _, err := exec.LookPath("dlv"); err == nil {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := os.Stat(filepath.Join(home, "go", "bin", "dlv")); err == nil {
			return true
		}
	}
	return false
}

func initGitRepoForTest(t *testing.T, dir, msg string) bool {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		return false
	}
	run := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=GodeTest",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=GodeTest",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		return cmd.Run()
	}
	if err := run("init"); err != nil {
		return false
	}
	if err := run("config", "user.name", "GodeTest"); err != nil {
		return false
	}
	if err := run("config", "user.email", "test@example.com"); err != nil {
		return false
	}
	if err := run("add", "."); err != nil {
		return false
	}
	if err := run("commit", "-m", msg); err != nil {
		return false
	}
	return true
}

func TestMCPMultiRootWorkspaceAndIPCBridge(t *testing.T) {
	base := t.TempDir()
	alphaDir := filepath.Join(base, "alpha")
	betaDir := filepath.Join(base, "beta")

	write := func(abs, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(filepath.Join(alphaDir, "go.mod"), "module example.com/alpha\n\ngo 1.22\n")
	write(filepath.Join(alphaDir, "alpha.go"), "package alpha\n\n// MULTI_TOKEN alpha\nfunc Add(a, b int) int { return a + b }\n")
	write(filepath.Join(alphaDir, "alpha_test.go"), "package alpha\n\nimport \"testing\"\n\nfunc TestAlphaAdd(t *testing.T) {\n\tif Add(2, 3) != 5 { t.Fatal(\"bad\") }\n}\n")

	write(filepath.Join(betaDir, "go.mod"), "module example.com/beta\n\ngo 1.22\n")
	write(filepath.Join(betaDir, "beta.go"), "package beta\n\n// MULTI_TOKEN beta\nfunc Mul(a, b int) int {\n\treturn a * b\n}\n\nfunc Double(x int) int {\n\treturn Mul(x, 2)\n}\n")
	write(filepath.Join(betaDir, "beta_test.go"), "package beta\n\nimport \"testing\"\n\nfunc TestBetaMul(t *testing.T) {\n\tif Mul(6, 7) != 42 { t.Fatal(\"bad\") }\n}\n")

	hasGit := initGitRepoForTest(t, alphaDir, "init alpha") && initGitRepoForTest(t, betaDir, "init beta")

	eng, err := engine.New(alphaDir, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	if _, added, err := eng.AddWorkspaceRoot(betaDir); err != nil || !added {
		t.Fatalf("AddWorkspaceRoot(beta): added=%v err=%v", added, err)
	}
	eng.ConfigureLSPs([]lsp.ServerConfig{lsp.GoplsConfig()})
	eng.SetAutoStartLSP(true)

	ipcSrv, err := ipc.Listen(alphaDir, eng)
	if err != nil {
		t.Fatalf("ipc.Listen: %v", err)
	}
	defer ipcSrv.Close()

	ipcCli, err := ipc.Dial(alphaDir)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer ipcCli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	srv := mcpserver.New(ipcCli)
	t1, t2 := mcp.NewInMemoryTransports()
	srvSession, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer srvSession.Close()

	cli := mcp.NewClient(&mcp.Implementation{Name: "multiroot-client", Version: "0.1.0"}, nil)
	cliSession, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	defer cliSession.Close()

	callRaw := func(name string, args map[string]any) (*mcp.CallToolResult, string) {
		t.Helper()
		res, err := cliSession.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool(%s) transport error: %v", name, err)
		}
		var out strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				out.WriteString(tc.Text)
			}
		}
		return res, out.String()
	}
	callTool := func(name string, args map[string]any) string {
		t.Helper()
		res, out := callRaw(name, args)
		if res.IsError {
			t.Fatalf("CallTool(%s) returned tool error: %s", name, out)
		}
		return out
	}

	// 1. workspace_roots & editor_context expose both mounted projects.
	rootsOut := callTool("workspace_roots", nil)
	if !strings.Contains(rootsOut, `"multi_root": true`) || !strings.Contains(rootsOut, `"name": "alpha"`) || !strings.Contains(rootsOut, `"name": "beta"`) {
		t.Fatalf("unexpected workspace_roots output: %s", rootsOut)
	}
	ctxOut := callTool("editor_context", nil)
	if !strings.Contains(ctxOut, `"multi_root": true`) || !strings.Contains(ctxOut, `"name": "beta"`) {
		t.Fatalf("expected multi-root roots in editor_context, got: %s", ctxOut)
	}

	// 2. workspace_files lists both roots and supports root filtering + unknown root error.
	allFiles := callTool("workspace_files", nil)
	if !strings.Contains(allFiles, "alpha/alpha.go") || !strings.Contains(allFiles, "beta/beta.go") {
		t.Fatalf("workspace_files missing expected multi-root entries: %s", allFiles)
	}
	betaFiles := callTool("workspace_files", map[string]any{"root": "beta"})
	if !strings.Contains(betaFiles, "beta/beta.go") || strings.Contains(betaFiles, "alpha/alpha.go") {
		t.Fatalf("workspace_files(root=beta) mismatch: %s", betaFiles)
	}
	if res, msg := callRaw("workspace_files", map[string]any{"root": "gamma"}); !res.IsError || !strings.Contains(msg, "beta") {
		t.Fatalf("expected tool error listing available roots for unknown root, got isError=%v msg=%s", res.IsError, msg)
	}

	// 3. workspace_search spans all roots and supports root scoping.
	searchAll := callTool("workspace_search", map[string]any{"query": "MULTI_TOKEN"})
	if !strings.Contains(searchAll, "alpha/alpha.go") || !strings.Contains(searchAll, "beta/beta.go") {
		t.Fatalf("workspace_search(all) missing hits across both roots: %s", searchAll)
	}
	searchBeta := callTool("workspace_search", map[string]any{"query": "MULTI_TOKEN", "root": "beta"})
	if !strings.Contains(searchBeta, "beta/beta.go") || strings.Contains(searchBeta, "alpha/alpha.go") {
		t.Fatalf("workspace_search(root=beta) mismatch: %s", searchBeta)
	}

	// 4. editor_open, editor_read, editor_edit on secondary root beta.
	openOut := callTool("editor_open", map[string]any{"path": "beta/beta.go", "line": 4, "col": 6})
	if !strings.Contains(openOut, "Opened beta/beta.go") {
		t.Fatalf("unexpected editor_open output: %s", openOut)
	}
	readOut := callTool("editor_read", map[string]any{"path": "beta/beta.go"})
	if !strings.Contains(readOut, "func Mul") {
		t.Fatalf("unexpected editor_read output: %s", readOut)
	}
	editOut := callTool("editor_edit", map[string]any{
		"path":     "beta/beta.go",
		"old_text": "// MULTI_TOKEN beta",
		"new_text": "// MULTI_TOKEN beta edited",
		"save":     true,
	})
	if !strings.Contains(editOut, `"rel_path": "beta/beta.go"`) || !strings.Contains(editOut, `"saved": true`) {
		t.Fatalf("unexpected editor_edit output: %s", editOut)
	}

	// 5. File CRUD in secondary root returns virtual paths (not ../beta/...) and protects root dir.
	createOut := callTool("workspace_create_file", map[string]any{"path": "beta/tmp.go", "content": "package beta\n"})
	if !strings.Contains(createOut, `"created": "beta/tmp.go"`) {
		t.Fatalf("expected virtual rel path from workspace_create_file, got: %s", createOut)
	}
	renameOut := callTool("workspace_rename_path", map[string]any{"old_path": "beta/tmp.go", "new_path": "beta/tmp2.go"})
	if !strings.Contains(renameOut, `"renamed": "beta/tmp2.go"`) {
		t.Fatalf("expected virtual rel path from workspace_rename_path, got: %s", renameOut)
	}
	callTool("workspace_delete_path", map[string]any{"path": "beta/tmp2.go"})
	if res, _ := callRaw("workspace_delete_path", map[string]any{"path": "beta"}); !res.IsError {
		t.Fatalf("expected workspace_delete_path('beta') to reject deleting a workspace root")
	}

	// 6. Go toolchain (go_test_run, go_build, go_vet) works on secondary root via root arg AND package prefix.
	testExplicit := callTool("go_test_run", map[string]any{"root": "beta", "package": "."})
	if !strings.Contains(testExplicit, `"passed": 1`) || !strings.Contains(testExplicit, `"TestBetaMul"`) {
		t.Fatalf("go_test_run(root=beta) mismatch: %s", testExplicit)
	}
	testInferred := callTool("go_test_run", map[string]any{"package": "./beta/..."})
	if !strings.Contains(testInferred, `"passed": 1`) || !strings.Contains(testInferred, `"TestBetaMul"`) {
		t.Fatalf("go_test_run(package=./beta/...) mismatch: %s", testInferred)
	}
	buildBeta := callTool("go_build", map[string]any{"root": "beta", "package": "./..."})
	if !strings.Contains(buildBeta, `"ok": true`) || !strings.Contains(buildBeta, `"root": "beta"`) {
		t.Fatalf("go_build(root=beta) mismatch: %s", buildBeta)
	}
	vetBeta := callTool("go_vet", map[string]any{"package": "./beta/..."})
	if !strings.Contains(vetBeta, `"ok": true`) || !strings.Contains(vetBeta, `"root": "beta"`) {
		t.Fatalf("go_vet(package=./beta/...) mismatch: %s", vetBeta)
	}

	// 7. Multi-root Git tools (git_status all/targeted, auto-routed git_diff/git_blame/git_stage, targeted git_commit/git_log).
	if hasGit {
		statusAll := callTool("git_status", nil)
		if !strings.Contains(statusAll, `"multi_root": true`) || !strings.Contains(statusAll, `"name": "alpha"`) || !strings.Contains(statusAll, `"name": "beta"`) || !strings.Contains(statusAll, "beta.go") {
			t.Fatalf("git_status(all) mismatch: %s", statusAll)
		}
		statusBeta := callTool("git_status", map[string]any{"root": "beta"})
		if !strings.Contains(statusBeta, `"IsRepo": true`) || !strings.Contains(statusBeta, "beta.go") {
			t.Fatalf("git_status(root=beta) mismatch: %s", statusBeta)
		}
		diffBeta := callTool("git_diff", map[string]any{"path": "beta/beta.go"})
		if !strings.Contains(diffBeta, "MULTI_TOKEN beta edited") {
			t.Fatalf("git_diff(beta/beta.go) mismatch: %s", diffBeta)
		}
		blameBeta := callTool("git_blame", map[string]any{"path": "beta/beta.go"})
		if !strings.Contains(blameBeta, "GodeTest") {
			t.Fatalf("git_blame(beta/beta.go) mismatch: %s", blameBeta)
		}
		callTool("git_stage", map[string]any{"paths": []string{"beta/beta.go"}})
		callTool("git_commit", map[string]any{"root": "beta", "message": "update beta via mcp"})

		logBeta := callTool("git_log", map[string]any{"root": "beta", "limit": 5})
		if !strings.Contains(logBeta, "update beta via mcp") {
			t.Fatalf("git_log(root=beta) missing new commit: %s", logBeta)
		}
		logAlpha := callTool("git_log", map[string]any{"root": "alpha", "limit": 5})
		if strings.Contains(logAlpha, "update beta via mcp") || !strings.Contains(logAlpha, "init alpha") {
			t.Fatalf("git_log(root=alpha) unexpectedly mixed with beta commits: %s", logAlpha)
		}
	}

	// 8. Per-root gopls via MCP on attached secondary module beta (skip if gopls unavailable).
	if lsp.ResolveBinary("gopls") != "" {
		symsBeta := callTool("lsp_symbols", map[string]any{"path": "beta/beta.go"})
		if !strings.Contains(symsBeta, "Mul") || !strings.Contains(symsBeta, "Double") {
			t.Fatalf("lsp_symbols(beta/beta.go) mismatch: %s", symsBeta)
		}
		defBeta := callTool("lsp_definition", map[string]any{"path": "beta/beta.go", "line": 9, "col": 9})
		if !strings.Contains(defBeta, `"rel_path": "beta/beta.go"`) {
			t.Fatalf("lsp_definition(beta/beta.go) expected virtual rel_path 'beta/beta.go', got: %s", defBeta)
		}
	}
}

type m1FakeService struct {
	engine.Service

	mu          sync.Mutex
	permCalls   []string
	recordCalls []engine.MCPCallRecord

	lastCallHier struct {
		path      string
		line      int
		col       int
		direction string
		maxDepth  int
	}
	lastTypeHier struct {
		path      string
		line      int
		col       int
		direction string
		maxDepth  int
	}
	lastSetVar struct {
		parentRef int
		name      string
		value     string
	}
	watches          []string
	breakpointsMuted bool
	exceptionFilters []string
	bps              map[string]engine.Breakpoint
	bpSpecUpdates    int
}

func newM1FakeService() *m1FakeService {
	return &m1FakeService{
		watches: []string{"initExpr"},
		bps:     make(map[string]engine.Breakpoint),
	}
}

func (f *m1FakeService) RequestMCPPermission(_ context.Context, tool, risk, _ string) error {
	f.mu.Lock()
	f.permCalls = append(f.permCalls, tool+":"+risk)
	f.mu.Unlock()
	return nil
}

func (f *m1FakeService) RecordMCPCall(_ context.Context, rec engine.MCPCallRecord) error {
	f.mu.Lock()
	f.recordCalls = append(f.recordCalls, rec)
	f.mu.Unlock()
	return nil
}

func (f *m1FakeService) CallHierarchy(_ context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	f.mu.Lock()
	f.lastCallHier.path = path
	f.lastCallHier.line = line
	f.lastCallHier.col = col
	f.lastCallHier.direction = direction
	f.lastCallHier.maxDepth = maxDepth
	f.mu.Unlock()
	return []engine.HierarchyNode{
		{
			Key:     "file:///ws/" + path + ":10:Serve",
			Name:    "Serve",
			Kind:    "function",
			Path:    "/ws/" + path,
			RelPath: path,
			Line:    line,
			Col:     col,
			Children: []engine.HierarchyNode{
				{Key: "file:///ws/" + path + ":2:main", Name: "main", Kind: "function", Path: "/ws/" + path, RelPath: path, Line: 2, Col: 6},
			},
		},
	}, nil
}

func (f *m1FakeService) TypeHierarchy(_ context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	f.mu.Lock()
	f.lastTypeHier.path = path
	f.lastTypeHier.line = line
	f.lastTypeHier.col = col
	f.lastTypeHier.direction = direction
	f.lastTypeHier.maxDepth = maxDepth
	f.mu.Unlock()
	return []engine.HierarchyNode{
		{
			Key:     "file:///ws/" + path + ":5:Reader",
			Name:    "Reader",
			Kind:    "interface",
			Path:    "/ws/" + path,
			RelPath: path,
			Line:    line,
			Col:     col,
		},
	}, nil
}

func (f *m1FakeService) DebugState(_ context.Context) (*dap.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vars := make([]dap.Variable, 0, len(f.watches))
	for _, w := range f.watches {
		vars = append(vars, dap.Variable{Name: w, Value: "val(" + w + ")", Type: "int"})
	}
	return &dap.Snapshot{
		State:            "paused",
		Watches:          vars,
		BreakpointsMuted: f.breakpointsMuted,
		ExceptionFilters: append([]string(nil), f.exceptionFilters...),
	}, nil
}

func (f *m1FakeService) DebugSetVariable(_ context.Context, parentRef int, name, value string) (dap.Variable, error) {
	f.mu.Lock()
	f.lastSetVar.parentRef = parentRef
	f.lastSetVar.name = name
	f.lastSetVar.value = value
	f.mu.Unlock()
	return dap.Variable{
		Name:      name,
		Value:     value,
		Type:      "int",
		ParentRef: parentRef,
	}, nil
}

func (f *m1FakeService) DebugWatches(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.watches...), nil
}

func (f *m1FakeService) DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error) {
	f.mu.Lock()
	f.watches = append([]string(nil), exprs...)
	f.mu.Unlock()
	return f.DebugState(ctx)
}

func (f *m1FakeService) DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error) {
	f.mu.Lock()
	f.breakpointsMuted = muted
	f.mu.Unlock()
	return f.DebugState(ctx)
}

func (f *m1FakeService) DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error) {
	f.mu.Lock()
	f.exceptionFilters = append([]string(nil), filters...)
	f.mu.Unlock()
	return f.DebugState(ctx)
}

func (f *m1FakeService) ToggleBreakpoint(_ context.Context, path string, line int, condition, source string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s:%d", path, line)
	if _, exists := f.bps[key]; exists {
		delete(f.bps, key)
		return false, nil
	}
	f.bps[key] = engine.Breakpoint{
		Path:      path,
		RelPath:   path,
		Line:      line,
		Condition: condition,
		Source:    source,
	}
	return true, nil
}

func (f *m1FakeService) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s:%d", path, line)
	bp := f.bps[key]
	if enabled != nil {
		v := *enabled
		bp.Enabled = &v
	}
	bp.Condition = condition
	bp.HitCondition = hitCondition
	bp.LogMessage = logMessage
	f.bps[key] = bp
	f.bpSpecUpdates++
	return nil
}

func (f *m1FakeService) ListBreakpoints(_ context.Context) ([]engine.Breakpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]engine.Breakpoint, 0, len(f.bps))
	for _, bp := range f.bps {
		out = append(out, bp)
	}
	return out, nil
}

type minimalUnsupportedService struct {
	engine.Service
}

func (minimalUnsupportedService) RequestMCPPermission(context.Context, string, string, string) error {
	return nil
}

func (minimalUnsupportedService) RecordMCPCall(context.Context, engine.MCPCallRecord) error {
	return nil
}

func connectInMemoryMCP(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
	srvSess, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	t.Cleanup(func() { _ = srvSess.Close() })

	cli := mcp.NewClient(&mcp.Implementation{Name: "m1-test-client", Version: "0.1.0"}, nil)
	cliSess, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	t.Cleanup(func() { _ = cliSess.Close() })
	return cliSess
}

func callMCPTool(t *testing.T, sess *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport error: %v", name, err)
	}
	var out strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			out.WriteString(tc.Text)
		}
	}
	return res, out.String()
}

func TestMCPM1HierarchyAndDebugTools(t *testing.T) {
	fake := newM1FakeService()
	sess := connectInMemoryMCP(t, mcpserver.New(fake))

	// 1. lsp_call_hierarchy defaults (direction="incoming", max_depth=2) and explicit args.
	res, txt := callMCPTool(t, sess, "lsp_call_hierarchy", map[string]any{
		"path": "main.go",
		"line": 10,
		"col":  6,
	})
	if res.IsError {
		t.Fatalf("lsp_call_hierarchy default failed: %s", txt)
	}
	if fake.lastCallHier.direction != "incoming" || fake.lastCallHier.maxDepth != 2 {
		t.Fatalf("expected default direction=incoming max_depth=2, got %+v", fake.lastCallHier)
	}
	var callNodes []engine.HierarchyNode
	if err := json.Unmarshal([]byte(txt), &callNodes); err != nil || len(callNodes) != 1 || len(callNodes[0].Children) != 1 {
		t.Fatalf("unexpected lsp_call_hierarchy payload: err=%v txt=%s", err, txt)
	}

	res, txt = callMCPTool(t, sess, "lsp_call_hierarchy", map[string]any{
		"path":      "main.go",
		"line":      10,
		"col":       6,
		"direction": "outgoing",
		"max_depth": 4,
	})
	if res.IsError || fake.lastCallHier.direction != "outgoing" || fake.lastCallHier.maxDepth != 4 {
		t.Fatalf("lsp_call_hierarchy explicit failed: isErr=%v txt=%s args=%+v", res.IsError, txt, fake.lastCallHier)
	}

	res, _ = callMCPTool(t, sess, "lsp_call_hierarchy", map[string]any{
		"path":      "main.go",
		"line":      10,
		"col":       6,
		"direction": "sideways",
	})
	if !res.IsError {
		t.Fatalf("expected error for invalid lsp_call_hierarchy direction")
	}

	// 2. lsp_type_hierarchy defaults (direction="supertypes", max_depth=2) and explicit args.
	res, txt = callMCPTool(t, sess, "lsp_type_hierarchy", map[string]any{
		"path": "types.go",
		"line": 5,
		"col":  6,
	})
	if res.IsError {
		t.Fatalf("lsp_type_hierarchy default failed: %s", txt)
	}
	if fake.lastTypeHier.direction != "supertypes" || fake.lastTypeHier.maxDepth != 2 {
		t.Fatalf("expected default direction=supertypes max_depth=2, got %+v", fake.lastTypeHier)
	}
	var typeNodes []engine.HierarchyNode
	if err := json.Unmarshal([]byte(txt), &typeNodes); err != nil || len(typeNodes) != 1 || typeNodes[0].Name != "Reader" {
		t.Fatalf("unexpected lsp_type_hierarchy payload: err=%v txt=%s", err, txt)
	}

	res, txt = callMCPTool(t, sess, "lsp_type_hierarchy", map[string]any{
		"path":      "types.go",
		"line":      5,
		"col":       6,
		"direction": "subtypes",
		"max_depth": 3,
	})
	if res.IsError || fake.lastTypeHier.direction != "subtypes" || fake.lastTypeHier.maxDepth != 3 {
		t.Fatalf("lsp_type_hierarchy explicit failed: isErr=%v txt=%s args=%+v", res.IsError, txt, fake.lastTypeHier)
	}

	res, _ = callMCPTool(t, sess, "lsp_type_hierarchy", map[string]any{
		"path":      "types.go",
		"line":      5,
		"col":       6,
		"direction": "invalid",
	})
	if !res.IsError {
		t.Fatalf("expected error for invalid lsp_type_hierarchy direction")
	}

	// 3. debug_set_variable
	res, txt = callMCPTool(t, sess, "debug_set_variable", map[string]any{
		"parent_ref": 12,
		"name":       "count",
		"value":      "99",
	})
	if res.IsError {
		t.Fatalf("debug_set_variable failed: %s", txt)
	}
	var updatedVar dap.Variable
	if err := json.Unmarshal([]byte(txt), &updatedVar); err != nil || updatedVar.Name != "count" || updatedVar.Value != "99" || updatedVar.ParentRef != 12 {
		t.Fatalf("unexpected debug_set_variable result: err=%v txt=%s", err, txt)
	}
	res, _ = callMCPTool(t, sess, "debug_set_variable", map[string]any{
		"parent_ref": 0,
		"name":       "count",
		"value":      "1",
	})
	if !res.IsError {
		t.Fatalf("expected error for parent_ref <= 0")
	}

	// 4. debug_watch: list, set, add, remove (by index, by expression with omitted index, and index=-1)
	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{"action": "list"})
	if res.IsError {
		t.Fatalf("debug_watch(list) failed: %s", txt)
	}
	var listResp struct {
		Expressions []string       `json:"expressions"`
		Watches     []dap.Variable `json:"watches"`
	}
	if err := json.Unmarshal([]byte(txt), &listResp); err != nil || !reflect.DeepEqual(listResp.Expressions, []string{"initExpr"}) || len(listResp.Watches) != 1 || listResp.Watches[0].Value != "val(initExpr)" {
		t.Fatalf("unexpected debug_watch(list) result: err=%v txt=%s", err, txt)
	}

	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{
		"action":      "set",
		"expressions": []string{"a", "b"},
	})
	if res.IsError {
		t.Fatalf("debug_watch(set) failed: %s", txt)
	}
	if !reflect.DeepEqual(fake.watches, []string{"a", "b"}) {
		t.Fatalf("expected watches [a b], got %v", fake.watches)
	}

	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{
		"action":     "add",
		"expression": "a + b",
	})
	if res.IsError {
		t.Fatalf("debug_watch(add) failed: %s", txt)
	}
	if !reflect.DeepEqual(fake.watches, []string{"a", "b", "a + b"}) {
		t.Fatalf("expected watches [a b a + b], got %v", fake.watches)
	}

	// Remove by expression WITHOUT specifying index (must NOT delete index 0!).
	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{
		"action":     "remove",
		"expression": "a + b",
	})
	if res.IsError {
		t.Fatalf("debug_watch(remove by expression) failed: %s", txt)
	}
	if !reflect.DeepEqual(fake.watches, []string{"a", "b"}) {
		t.Fatalf("remove by expression should keep index 0 and remove 'a + b', got %v", fake.watches)
	}

	// Remove by index 0.
	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{
		"action": "remove",
		"index":  0,
	})
	if res.IsError {
		t.Fatalf("debug_watch(remove index=0) failed: %s", txt)
	}
	if !reflect.DeepEqual(fake.watches, []string{"b"}) {
		t.Fatalf("expected watches [b] after removing index 0, got %v", fake.watches)
	}

	// Remove with index=-1 and expression="b".
	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{
		"action":     "remove",
		"index":      -1,
		"expression": "b",
	})
	if res.IsError {
		t.Fatalf("debug_watch(remove index=-1, expr=b) failed: %s", txt)
	}
	if len(fake.watches) != 0 {
		t.Fatalf("expected empty watches, got %v", fake.watches)
	}

	// Invalid debug_watch calls return errors.
	if res, _ = callMCPTool(t, sess, "debug_watch", map[string]any{"action": "remove", "index": 0}); !res.IsError {
		t.Fatalf("expected error removing out-of-range index on empty watches")
	}
	if res, _ = callMCPTool(t, sess, "debug_watch", map[string]any{"action": "bogus"}); !res.IsError {
		t.Fatalf("expected error for unknown debug_watch action")
	}

	// 5. debug_toggle_breakpoint backwards compatibility + optional hit_condition/log_message/enabled.
	res, txt = callMCPTool(t, sess, "debug_toggle_breakpoint", map[string]any{
		"path":      "main.go",
		"line":      10,
		"condition": "x > 0",
	})
	if res.IsError || !strings.Contains(txt, "added") || fake.bpSpecUpdates != 0 {
		t.Fatalf("backwards-compatible toggle failed: isErr=%v txt=%s updates=%d", res.IsError, txt, fake.bpSpecUpdates)
	}

	res, txt = callMCPTool(t, sess, "debug_toggle_breakpoint", map[string]any{
		"path":          "main.go",
		"line":          20,
		"condition":     "i > 1",
		"hit_condition": "== 3",
		"log_message":   "val={i}",
		"enabled":       false,
	})
	if res.IsError || !strings.Contains(txt, "added") || fake.bpSpecUpdates != 1 {
		t.Fatalf("extended toggle failed: isErr=%v txt=%s updates=%d", res.IsError, txt, fake.bpSpecUpdates)
	}
	_, bpsTxt := callMCPTool(t, sess, "debug_list_breakpoints", nil)
	if !strings.Contains(bpsTxt, `"hit_condition": "== 3"`) || !strings.Contains(bpsTxt, `"log_message": "val={i}"`) || !strings.Contains(bpsTxt, `"enabled": false`) {
		t.Fatalf("expected extended breakpoint fields in debug_list_breakpoints, got: %s", bpsTxt)
	}

	// Verify Passenger permission risks were checked for debug tools and NOT for read-only hierarchy tools.
	joinedPerms := strings.Join(fake.permCalls, ",")
	if !strings.Contains(joinedPerms, "debug_set_variable:debug") || !strings.Contains(joinedPerms, "debug_watch:debug") {
		t.Fatalf("expected debug permission checks, got: %v", fake.permCalls)
	}
	if strings.Contains(joinedPerms, "lsp_call_hierarchy") || strings.Contains(joinedPerms, "lsp_type_hierarchy") {
		t.Fatalf("hierarchy tools should be read-only (risk \"\"), got permCalls: %v", fake.permCalls)
	}
}

func TestMCPM1UnsupportedBackendErrors(t *testing.T) {
	sess := connectInMemoryMCP(t, mcpserver.New(minimalUnsupportedService{}))

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"lsp_call_hierarchy", map[string]any{"path": "main.go", "line": 1, "col": 1}},
		{"lsp_type_hierarchy", map[string]any{"path": "main.go", "line": 1, "col": 1}},
		{"debug_set_variable", map[string]any{"parent_ref": 1, "name": "x", "value": "2"}},
		{"debug_watch", map[string]any{"action": "list"}},
	} {
		res, txt := callMCPTool(t, sess, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(strings.ToLower(txt), "not supported") {
			t.Errorf("%s on unsupported backend: isErr=%v txt=%q, want 'not supported' error", tc.tool, res.IsError, txt)
		}
	}
}

func TestRoutingServiceM1Delegation(t *testing.T) {
	wsA := filepath.Join(t.TempDir(), "alpha")
	wsB := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(wsA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsB, 0o755); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(wsA, "alpha.go")
	fileB := filepath.Join(wsB, "beta.go")
	if err := os.WriteFile(fileA, []byte("package alpha\n\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("package beta\n\nfunc Beta() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engine A: %v", err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engine B: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })

	reg := mcpserver.NewWindowRegistry()
	reg.Register(engA)
	reg.Register(engB)
	reg.MarkFocused(engA)

	router := mcpserver.NewRoutingService(reg, "", false)
	var _ engine.HierarchyProvider = router
	var _ engine.DebugAdvancedController = router

	ctx := context.Background()

	// 1. DebugAdvancedController methods route to focused window (alpha).
	if snap, err := router.DebugSetWatches(ctx, []string{"alphaExpr"}); err != nil || snap == nil {
		t.Fatalf("router.DebugSetWatches(alpha): snap=%+v err=%v", snap, err)
	}
	if snap, err := router.DebugSetBreakpointsMuted(ctx, true); err != nil || snap == nil || !snap.BreakpointsMuted {
		t.Fatalf("router.DebugSetBreakpointsMuted(alpha): snap=%+v err=%v", snap, err)
	}
	if snap, err := router.DebugSetExceptionFilters(ctx, []string{"panic"}); err != nil || snap == nil || !reflect.DeepEqual(snap.ExceptionFilters, []string{"panic"}) {
		t.Fatalf("router.DebugSetExceptionFilters(alpha): snap=%+v err=%v", snap, err)
	}
	if _, err := router.DebugSetVariable(ctx, 1, "x", "2"); err == nil || !strings.Contains(err.Error(), "no active debug session") {
		t.Fatalf("expected delegated no-active-session error from DebugSetVariable, got: %v", err)
	}

	// Verify alpha received watches while beta stayed empty.
	if wA, err := engA.DebugWatches(ctx); err != nil || !reflect.DeepEqual(wA, []string{"alphaExpr"}) {
		t.Fatalf("expected alpha watches [alphaExpr], got %v (err=%v)", wA, err)
	}
	if wB, err := engB.DebugWatches(ctx); err != nil || len(wB) != 0 {
		t.Fatalf("expected beta watches empty, got %v (err=%v)", wB, err)
	}

	// 2. Pin session to beta via MCP workspace_select and verify debug_watch routes to beta!
	srv := mcpserver.NewWithOptions(router, mcpserver.ServerOptions{
		Source:                 "builtin",
		SkipExternalPermission: true,
		Windows:                reg,
		SessionRouter:          router,
	})
	sess := connectInMemoryMCP(t, srv)

	res, txt := callMCPTool(t, sess, "workspace_select", map[string]any{"workspace": wsB})
	if res.IsError {
		t.Fatalf("workspace_select(beta) failed: %s", txt)
	}
	res, txt = callMCPTool(t, sess, "debug_watch", map[string]any{
		"action":     "add",
		"expression": "betaExpr",
	})
	if res.IsError {
		t.Fatalf("debug_watch(add on beta) failed: %s", txt)
	}
	if wB, err := engB.DebugWatches(ctx); err != nil || !reflect.DeepEqual(wB, []string{"betaExpr"}) {
		t.Fatalf("expected beta watches [betaExpr], got %v (err=%v)", wB, err)
	}
	if wA, err := engA.DebugWatches(ctx); err != nil || !reflect.DeepEqual(wA, []string{"alphaExpr"}) {
		t.Fatalf("expected alpha watches unchanged [alphaExpr], got %v (err=%v)", wA, err)
	}

	// 3. HierarchyProvider routes absolute paths to their owning window even when another window is pinned!
	// Currently pinned to beta; calling CallHierarchy & TypeHierarchy with fileA (inside alpha) must route to alpha.
	if _, err := router.CallHierarchy(ctx, fileA, 3, 6, "incoming", 2); err == nil {
		t.Fatalf("expected LSP-not-ready error without gopls")
	} else if strings.Contains(strings.ToLower(err.Error()), "escape") || strings.Contains(strings.ToLower(err.Error()), "outside") {
		t.Fatalf("CallHierarchy(fileA) misrouted to beta instead of alpha: %v", err)
	}
	if _, err := router.TypeHierarchy(ctx, fileA, 3, 6, "supertypes", 2); err == nil {
		t.Fatalf("expected LSP-not-ready error without gopls")
	} else if strings.Contains(strings.ToLower(err.Error()), "escape") || strings.Contains(strings.ToLower(err.Error()), "outside") {
		t.Fatalf("TypeHierarchy(fileA) misrouted to beta instead of alpha: %v", err)
	}
	acA, err := engA.ActiveContext(ctx)
	if err != nil {
		t.Fatalf("engA.ActiveContext: %v", err)
	}
	if !reflect.DeepEqual(acA.OpenFiles, []string{"alpha.go"}) {
		t.Fatalf("expected CallHierarchy/TypeHierarchy(fileA) to open alpha.go in window alpha, got open=%v", acA.OpenFiles)
	}

	// 4. Extended debug_toggle_breakpoint with absolute path in alpha auto-routes to alpha while beta is pinned.
	res, txt = callMCPTool(t, sess, "debug_toggle_breakpoint", map[string]any{
		"path":          fileA,
		"line":          3,
		"condition":     "x == 1",
		"hit_condition": ">= 2",
		"log_message":   "alpha hit",
		"enabled":       false,
	})
	if res.IsError {
		t.Fatalf("debug_toggle_breakpoint(fileA) failed: %s", txt)
	}
	bpsA, err := engA.ListBreakpoints(ctx)
	if err != nil || len(bpsA) != 1 || bpsA[0].HitCondition != ">= 2" || bpsA[0].LogMessage != "alpha hit" || bpsA[0].IsEnabled() {
		t.Fatalf("expected extended breakpoint on alpha, got %+v (err=%v)", bpsA, err)
	}
	bpsB, err := engB.ListBreakpoints(ctx)
	if err != nil || len(bpsB) != 0 {
		t.Fatalf("expected no breakpoints on beta, got %+v (err=%v)", bpsB, err)
	}
}

type m2FakeService struct {
	engine.Service

	mu          sync.Mutex
	permCalls   []string
	recordCalls []engine.MCPCallRecord

	launches       []dap.LaunchConfig
	selectedThread int
	dumpText       string
	procs          []dap.ProcessInfo
}

var _ engine.DebugM2Controller = (*m2FakeService)(nil)

func (f *m2FakeService) RequestMCPPermission(_ context.Context, tool, risk, _ string) error {
	f.mu.Lock()
	f.permCalls = append(f.permCalls, tool+":"+risk)
	f.mu.Unlock()
	return nil
}

func (f *m2FakeService) RecordMCPCall(_ context.Context, rec engine.MCPCallRecord) error {
	f.mu.Lock()
	f.recordCalls = append(f.recordCalls, rec)
	f.mu.Unlock()
	return nil
}

func (f *m2FakeService) DebugLaunch(_ context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	f.mu.Lock()
	f.launches = append(f.launches, cfg)
	f.mu.Unlock()
	return &dap.Snapshot{
		State: "running",
		Mode:  cfg.Mode,
	}, nil
}

func (f *m2FakeService) DebugSelectThread(_ context.Context, threadID int) (*dap.Snapshot, error) {
	f.mu.Lock()
	f.selectedThread = threadID
	f.mu.Unlock()
	return &dap.Snapshot{
		State:           "paused",
		StoppedThreadID: threadID,
		ActiveFrameID:   55,
		CurrentRelPath:  "worker.go",
		CurrentLine:     28,
		Stack: []dap.StackFrame{
			{ID: 55, Name: "main.worker", Path: "/ws/worker.go", RelPath: "worker.go", Line: 28, Col: 1},
		},
	}, nil
}

func (f *m2FakeService) DebugDumpGoroutines(_ context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dumpText, nil
}

func (f *m2FakeService) DiscoverDebugProcesses(_ context.Context) ([]dap.ProcessInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.procs == nil {
		return nil, nil
	}
	return append([]dap.ProcessInfo(nil), f.procs...), nil
}

func TestMCPM2DebugTools(t *testing.T) {
	fake := &m2FakeService{
		dumpText: "goroutine 1 [running]:\nmain.main()\n\t/ws/main.go:12\n\ngoroutine 7 [sleep]:\nmain.worker()\n\t/ws/worker.go:28\n",
		procs: []dap.ProcessInfo{
			{PID: 4242, PPID: 100, Name: "api-server", Cmdline: "/ws/bin/api-server -addr=:8080", IsGo: true, InWorkspace: true},
			{PID: 3100, PPID: 1, Name: "dlv", Cmdline: "dlv dap --listen=127.0.0.1:2345", IsGo: true, InWorkspace: false},
			{PID: 2001, PPID: 1, Name: "nginx", Cmdline: "nginx: master", IsGo: false, InWorkspace: false},
		},
	}
	sess := connectInMemoryMCP(t, mcpserver.New(fake))

	// 0. All 4 M2 tools must be advertised via ListTools with valid schemas.
	listRes, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	foundTools := make(map[string]bool)
	for _, tl := range listRes.Tools {
		foundTools[tl.Name] = true
	}
	for _, want := range []string{"debug_attach", "debug_select_thread", "debug_goroutine_dump", "debug_processes"} {
		if !foundTools[want] {
			t.Fatalf("ListTools missing expected M2 tool %q", want)
		}
	}

	// 1. debug_attach (local process attach with default mode)
	res, txt := callMCPTool(t, sess, "debug_attach", map[string]any{
		"process_id": 4242,
	})
	if res.IsError {
		t.Fatalf("debug_attach(local) failed: %s", txt)
	}
	if len(fake.launches) != 1 || fake.launches[0].Mode != "attach" || fake.launches[0].ProcessID != 4242 || !fake.launches[0].ShouldHideSystemGoroutines() {
		t.Fatalf("unexpected local attach LaunchConfig: %+v", fake.launches)
	}

	// 1b. debug_attach (remote Delve headless with substitute_path and hide_system_goroutines=false)
	res, txt = callMCPTool(t, sess, "debug_attach", map[string]any{
		"mode":        "remote",
		"remote_addr": "127.0.0.1:2345",
		"substitute_path": []map[string]any{
			{"from": "/local/repo", "to": "/app"},
		},
		"hide_system_goroutines": false,
	})
	if res.IsError {
		t.Fatalf("debug_attach(remote) failed: %s", txt)
	}
	gotRemote := fake.launches[1]
	wantSub := []dap.PathMapping{{From: "/local/repo", To: "/app"}}
	if gotRemote.Mode != "remote" || gotRemote.RemoteAddr != "127.0.0.1:2345" ||
		!reflect.DeepEqual(gotRemote.SubstitutePath, wantSub) ||
		gotRemote.HideSystemGoroutines == nil || *gotRemote.HideSystemGoroutines != false {
		t.Fatalf("unexpected remote attach LaunchConfig: %+v", gotRemote)
	}

	// 1c. debug_attach infers mode="remote" when remote_addr is passed without mode
	res, txt = callMCPTool(t, sess, "debug_attach", map[string]any{
		"remote_addr": "127.0.0.1:40000",
	})
	if res.IsError || fake.launches[2].Mode != "remote" || fake.launches[2].RemoteAddr != "127.0.0.1:40000" {
		t.Fatalf("debug_attach inferred remote failed: isErr=%v txt=%s cfg=%+v", res.IsError, txt, fake.launches[2])
	}

	// 1d. debug_attach accepts mode="local" alias and optional root -> WorkDir
	res, txt = callMCPTool(t, sess, "debug_attach", map[string]any{
		"mode":       "local",
		"process_id": 5555,
		"root":       "beta",
	})
	if res.IsError || fake.launches[3].Mode != "attach" || fake.launches[3].ProcessID != 5555 || fake.launches[3].WorkDir != "beta" {
		t.Fatalf("debug_attach local alias failed: isErr=%v txt=%s cfg=%+v", res.IsError, txt, fake.launches[3])
	}

	// 1e. debug_attach validation errors
	for _, badArgs := range []map[string]any{
		{},
		{"mode": "attach", "process_id": 0},
		{"mode": "remote"},
		{"mode": "bogus", "process_id": 123},
	} {
		if r, _ := callMCPTool(t, sess, "debug_attach", badArgs); !r.IsError {
			t.Fatalf("expected error for invalid debug_attach args %+v", badArgs)
		}
	}

	// 2. debug_select_thread
	res, txt = callMCPTool(t, sess, "debug_select_thread", map[string]any{"thread_id": 7})
	if res.IsError {
		t.Fatalf("debug_select_thread failed: %s", txt)
	}
	var snap dap.Snapshot
	if err := json.Unmarshal([]byte(txt), &snap); err != nil || snap.StoppedThreadID != 7 || snap.ActiveFrameID != 55 || fake.selectedThread != 7 {
		t.Fatalf("unexpected debug_select_thread result: err=%v snap=%+v selected=%d", err, snap, fake.selectedThread)
	}
	if r, _ := callMCPTool(t, sess, "debug_select_thread", map[string]any{"thread_id": 0}); !r.IsError {
		t.Fatalf("expected error for thread_id <= 0")
	}

	// 3. debug_goroutine_dump
	res, txt = callMCPTool(t, sess, "debug_goroutine_dump", nil)
	if res.IsError {
		t.Fatalf("debug_goroutine_dump failed: %s", txt)
	}
	if txt != fake.dumpText {
		t.Fatalf("debug_goroutine_dump mismatch:\ngot:  %q\nwant: %q", txt, fake.dumpText)
	}
	fake.mu.Lock()
	fake.dumpText = ""
	fake.mu.Unlock()
	res, txt = callMCPTool(t, sess, "debug_goroutine_dump", nil)
	if res.IsError || txt != "No goroutines." {
		t.Fatalf("empty debug_goroutine_dump = (isErr=%v, %q), want 'No goroutines.'", res.IsError, txt)
	}

	// 4. debug_processes
	res, txt = callMCPTool(t, sess, "debug_processes", nil)
	if res.IsError {
		t.Fatalf("debug_processes failed: %s", txt)
	}
	var gotProcs []dap.ProcessInfo
	if err := json.Unmarshal([]byte(txt), &gotProcs); err != nil || !reflect.DeepEqual(gotProcs, fake.procs) {
		t.Fatalf("debug_processes mismatch: err=%v got=%+v want=%+v", err, gotProcs, fake.procs)
	}
	fake.mu.Lock()
	fake.procs = nil
	fake.mu.Unlock()
	res, txt = callMCPTool(t, sess, "debug_processes", nil)
	if res.IsError || strings.TrimSpace(txt) != "[]" {
		t.Fatalf("nil debug_processes = (isErr=%v, %q), want '[]'", res.IsError, txt)
	}

	// 5. Verify Passenger permission risks: debug_attach & debug_select_thread have risk "debug";
	//    debug_goroutine_dump & debug_processes are read-only (risk "").
	joinedPerms := strings.Join(fake.permCalls, ",")
	if !strings.Contains(joinedPerms, "debug_attach:debug") || !strings.Contains(joinedPerms, "debug_select_thread:debug") {
		t.Fatalf("expected debug permission checks for debug_attach & debug_select_thread, got: %v", fake.permCalls)
	}
	if strings.Contains(joinedPerms, "debug_goroutine_dump") || strings.Contains(joinedPerms, "debug_processes") {
		t.Fatalf("debug_goroutine_dump and debug_processes should be read-only (risk \"\"), got permCalls: %v", fake.permCalls)
	}
}

func TestMCPM2UnsupportedBackendErrors(t *testing.T) {
	sess := connectInMemoryMCP(t, mcpserver.New(minimalUnsupportedService{}))

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"debug_select_thread", map[string]any{"thread_id": 1}},
		{"debug_goroutine_dump", nil},
		{"debug_processes", nil},
	} {
		res, txt := callMCPTool(t, sess, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(strings.ToLower(txt), "not supported") {
			t.Errorf("%s on unsupported backend: isErr=%v txt=%q, want 'not supported' error", tc.tool, res.IsError, txt)
		}
	}
}

func TestRoutingServiceM2Delegation(t *testing.T) {
	wsA := filepath.Join(t.TempDir(), "alpha")
	wsB := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(wsA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsB, 0o755); err != nil {
		t.Fatal(err)
	}

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engine A: %v", err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engine B: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })

	reg := mcpserver.NewWindowRegistry()
	reg.Register(engA)
	reg.Register(engB)
	reg.MarkFocused(engA)

	router := mcpserver.NewRoutingService(reg, "", false)
	var _ engine.DebugM2Controller = router

	ctx := context.Background()

	// 1. Direct RoutingService delegation to focused window (alpha).
	if _, err := router.DebugSelectThread(ctx, 1); err == nil || !strings.Contains(err.Error(), "no active debug session") {
		t.Fatalf("router.DebugSelectThread expected delegated no-active-session error, got: %v", err)
	}
	if _, err := router.DebugDumpGoroutines(ctx); err == nil || !strings.Contains(err.Error(), "no active debug session") {
		t.Fatalf("router.DebugDumpGoroutines expected delegated no-active-session error, got: %v", err)
	}
	if _, err := router.DiscoverDebugProcesses(ctx); err != nil && !strings.Contains(err.Error(), "discover processes:") {
		t.Fatalf("router.DiscoverDebugProcesses unexpected error: %v", err)
	}

	// 2. End-to-end MCP tool delegation over RoutingService + workspace_select to beta.
	srv := mcpserver.NewWithOptions(router, mcpserver.ServerOptions{
		Source:                 "builtin",
		SkipExternalPermission: true,
		Windows:                reg,
		SessionRouter:          router,
	})
	sess := connectInMemoryMCP(t, srv)

	res, txt := callMCPTool(t, sess, "workspace_select", map[string]any{"workspace": wsB})
	if res.IsError {
		t.Fatalf("workspace_select(beta) failed: %s", txt)
	}

	res, txt = callMCPTool(t, sess, "debug_processes", nil)
	if res.IsError {
		if !strings.Contains(txt, "discover processes:") {
			t.Fatalf("debug_processes on routed beta returned unexpected error: %s", txt)
		}
	} else {
		var procs []dap.ProcessInfo
		if err := json.Unmarshal([]byte(txt), &procs); err != nil {
			t.Fatalf("debug_processes returned invalid JSON: %v (raw=%s)", err, txt)
		}
	}

	res, txt = callMCPTool(t, sess, "debug_goroutine_dump", nil)
	if !res.IsError || !strings.Contains(txt, "no active debug session") {
		t.Fatalf("debug_goroutine_dump on routed beta expected no-active-session error, got isErr=%v txt=%q", res.IsError, txt)
	}
	res, txt = callMCPTool(t, sess, "debug_select_thread", map[string]any{"thread_id": 2})
	if !res.IsError || !strings.Contains(txt, "no active debug session") {
		t.Fatalf("debug_select_thread on routed beta expected no-active-session error, got isErr=%v txt=%q", res.IsError, txt)
	}
	// debug_attach routes through DebugLaunch to pinned window beta (unknown work_dir reports beta's available roots without launching dlv).
	res, txt = callMCPTool(t, sess, "debug_attach", map[string]any{"process_id": 1234, "work_dir": "nonexistent-root"})
	if !res.IsError || !strings.Contains(txt, "beta") {
		t.Fatalf("debug_attach on routed beta expected beta workspace root error, got isErr=%v txt=%q", res.IsError, txt)
	}

	// Verify MCP activity was recorded on pinned window beta (and not alpha).
	hasBetaTool := func(name string) bool {
		for _, rec := range engB.MCPActivity() {
			if rec.Tool == name {
				return true
			}
		}
		return false
	}
	for _, tool := range []string{"debug_processes", "debug_goroutine_dump", "debug_select_thread", "debug_attach"} {
		if !hasBetaTool(tool) {
			t.Fatalf("expected %s activity recorded on pinned window beta, got %+v", tool, engB.MCPActivity())
		}
	}
	for _, rec := range engA.MCPActivity() {
		if rec.Tool == "debug_processes" || rec.Tool == "debug_goroutine_dump" || rec.Tool == "debug_select_thread" || rec.Tool == "debug_attach" {
			t.Fatalf("unexpected M2 tool %s misrouted to alpha while beta was pinned", rec.Tool)
		}
	}
}

type m3DepsFakeService struct {
	engine.Service

	mu          sync.Mutex
	permCalls   []string
	recordCalls []engine.MCPCallRecord

	lastListRoot           string
	lastListIncludeUpdates bool
	graphs                 []*deps.DependencyGraph
	listErr                error

	lastSyncRoot       string
	lastSyncProviderID string
	lastSyncActionID   string
	syncOut            string
	syncErr            error

	lastVulnRoot       string
	lastVulnProviderID string
	vulns              []deps.VulnAlert
	vulnErr            error
}

var _ engine.DepsController = (*m3DepsFakeService)(nil)

func (f *m3DepsFakeService) RequestMCPPermission(_ context.Context, tool, risk, _ string) error {
	f.mu.Lock()
	f.permCalls = append(f.permCalls, tool+":"+risk)
	f.mu.Unlock()
	return nil
}

func (f *m3DepsFakeService) RecordMCPCall(_ context.Context, rec engine.MCPCallRecord) error {
	f.mu.Lock()
	f.recordCalls = append(f.recordCalls, rec)
	f.mu.Unlock()
	return nil
}

func (f *m3DepsFakeService) DepsList(_ context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastListRoot = root
	f.lastListIncludeUpdates = includeUpdates
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.graphs, nil
}

func (f *m3DepsFakeService) DepsSync(_ context.Context, root, providerID, actionID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSyncRoot = root
	f.lastSyncProviderID = providerID
	f.lastSyncActionID = actionID
	if f.syncErr != nil {
		return f.syncOut, f.syncErr
	}
	return f.syncOut, nil
}

func (f *m3DepsFakeService) DepsVulnCheck(_ context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastVulnRoot = root
	f.lastVulnProviderID = providerID
	if f.vulnErr != nil {
		return nil, f.vulnErr
	}
	if f.vulns == nil {
		return nil, nil
	}
	return append([]deps.VulnAlert(nil), f.vulns...), nil
}

func TestMCPM3DepsTools(t *testing.T) {
	loadedAt := time.Date(2026, 12, 11, 8, 30, 0, 0, time.UTC)
	wantGraphs := []*deps.DependencyGraph{
		{
			ProviderID: "go",
			Module: deps.ModuleDescriptor{
				ProviderID:   "go",
				DisplayName:  "Go Modules",
				Name:         "example.com/service",
				Version:      "1.24.0",
				RootDir:      "/ws/service",
				ManifestPath: "/ws/service/go.mod",
			},
			LoadedAt: loadedAt,
			Nodes: []*deps.DependencyNode{
				{
					ID:            "golang.org/x/sync",
					Name:          "golang.org/x/sync",
					Version:       "v0.9.0",
					LatestVersion: "v0.10.0",
					Direct:        true,
					Scope:         "direct",
				},
			},
		},
	}
	wantAlerts := []deps.VulnAlert{
		{
			ID:           "GO-2026-4321",
			Aliases:      []string{"CVE-2026-4321"},
			Summary:      "Example vulnerability",
			Module:       "golang.org/x/net",
			FoundVersion: "v0.29.0",
			FixedVersion: "v0.33.0",
		},
	}

	fake := &m3DepsFakeService{
		graphs:  wantGraphs,
		syncOut: "go: tidied example.com/service\n",
		vulns:   wantAlerts,
	}
	sess := connectInMemoryMCP(t, mcpserver.New(fake))

	// 0. All 3 M3 deps tools must be advertised via ListTools.
	listRes, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	foundTools := make(map[string]bool)
	for _, tl := range listRes.Tools {
		foundTools[tl.Name] = true
	}
	for _, want := range []string{"deps_list", "deps_sync", "deps_vulncheck"} {
		if !foundTools[want] {
			t.Fatalf("ListTools missing expected M3 deps tool %q", want)
		}
	}

	// 1. deps_list with populated graphs + nil normalization to [].
	res, txt := callMCPTool(t, sess, "deps_list", map[string]any{
		"root":            "service",
		"include_updates": true,
	})
	if res.IsError {
		t.Fatalf("deps_list failed: %s", txt)
	}
	if fake.lastListRoot != "service" || !fake.lastListIncludeUpdates {
		t.Fatalf("deps_list args mismatch: root=%q includeUpdates=%v", fake.lastListRoot, fake.lastListIncludeUpdates)
	}
	var gotGraphs []*deps.DependencyGraph
	if err := json.Unmarshal([]byte(txt), &gotGraphs); err != nil || !reflect.DeepEqual(gotGraphs, wantGraphs) {
		t.Fatalf("deps_list payload mismatch: err=%v got=%+v want=%+v", err, gotGraphs, wantGraphs)
	}

	fake.mu.Lock()
	fake.graphs = nil
	fake.mu.Unlock()
	res, txt = callMCPTool(t, sess, "deps_list", nil)
	if res.IsError || strings.TrimSpace(txt) != "[]" {
		t.Fatalf("nil deps_list = (isErr=%v, %q), want '[]'", res.IsError, txt)
	}

	// 2. deps_sync returns command output text, handles empty output, and surfaces errors with output.
	res, txt = callMCPTool(t, sess, "deps_sync", map[string]any{
		"root":        "service",
		"provider_id": "go",
		"action_id":   "tidy",
	})
	if res.IsError {
		t.Fatalf("deps_sync failed: %s", txt)
	}
	if fake.lastSyncRoot != "service" || fake.lastSyncProviderID != "go" || fake.lastSyncActionID != "tidy" {
		t.Fatalf("deps_sync args mismatch: root=%q provider=%q action=%q", fake.lastSyncRoot, fake.lastSyncProviderID, fake.lastSyncActionID)
	}
	if txt != "go: tidied example.com/service\n" {
		t.Fatalf("deps_sync output = %q, want %q", txt, "go: tidied example.com/service\n")
	}

	fake.mu.Lock()
	fake.syncOut = ""
	fake.mu.Unlock()
	res, txt = callMCPTool(t, sess, "deps_sync", map[string]any{"provider_id": "maven"})
	if res.IsError || strings.TrimSpace(txt) == "" {
		t.Fatalf("empty-output deps_sync = (isErr=%v, %q), want non-empty completion text", res.IsError, txt)
	}

	fake.mu.Lock()
	fake.syncOut = "missing go.sum entry"
	fake.syncErr = errors.New("exit status 1")
	fake.mu.Unlock()
	res, txt = callMCPTool(t, sess, "deps_sync", map[string]any{"provider_id": "go", "action_id": "tidy"})
	if !res.IsError || !strings.Contains(txt, "exit status 1") || !strings.Contains(txt, "missing go.sum entry") {
		t.Fatalf("failing deps_sync = (isErr=%v, %q), want both error and output", res.IsError, txt)
	}
	fake.mu.Lock()
	fake.syncErr = nil
	fake.mu.Unlock()

	// 3. deps_vulncheck with alerts + nil normalization to [].
	res, txt = callMCPTool(t, sess, "deps_vulncheck", map[string]any{
		"root":        "service",
		"provider_id": "go",
	})
	if res.IsError {
		t.Fatalf("deps_vulncheck failed: %s", txt)
	}
	if fake.lastVulnRoot != "service" || fake.lastVulnProviderID != "go" {
		t.Fatalf("deps_vulncheck args mismatch: root=%q provider=%q", fake.lastVulnRoot, fake.lastVulnProviderID)
	}
	var gotAlerts []deps.VulnAlert
	if err := json.Unmarshal([]byte(txt), &gotAlerts); err != nil || !reflect.DeepEqual(gotAlerts, wantAlerts) {
		t.Fatalf("deps_vulncheck payload mismatch: err=%v got=%+v want=%+v", err, gotAlerts, wantAlerts)
	}

	fake.mu.Lock()
	fake.vulns = nil
	fake.mu.Unlock()
	res, txt = callMCPTool(t, sess, "deps_vulncheck", nil)
	if res.IsError || strings.TrimSpace(txt) != "[]" {
		t.Fatalf("nil deps_vulncheck = (isErr=%v, %q), want '[]'", res.IsError, txt)
	}

	// 4. Verify Passenger permission risks: deps_list is read-only (risk "");
	//    deps_sync and deps_vulncheck require risk "exec".
	joinedPerms := strings.Join(fake.permCalls, ",")
	if strings.Contains(joinedPerms, "deps_list") {
		t.Fatalf("deps_list should be read-only (risk \"\"), got permCalls: %v", fake.permCalls)
	}
	if !strings.Contains(joinedPerms, "deps_sync:exec") || !strings.Contains(joinedPerms, "deps_vulncheck:exec") {
		t.Fatalf("expected exec permission checks for deps_sync & deps_vulncheck, got: %v", fake.permCalls)
	}

	// 5. Unsupported backend returns clear 'not supported' errors for all 3 tools.
	unsupportedSess := connectInMemoryMCP(t, mcpserver.New(minimalUnsupportedService{}))
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"deps_list", nil},
		{"deps_sync", map[string]any{"provider_id": "go"}},
		{"deps_vulncheck", map[string]any{"provider_id": "go"}},
	} {
		r, msg := callMCPTool(t, unsupportedSess, tc.tool, tc.args)
		if !r.IsError || !strings.Contains(strings.ToLower(msg), "not supported") {
			t.Errorf("%s on unsupported backend: isErr=%v txt=%q, want 'not supported' error", tc.tool, r.IsError, msg)
		}
	}
}

type m3StubDepsProvider struct {
	modName string
	depID   string
	depVer  string
	latest  string
	vulnID  string
}

var (
	_ deps.BuildProvider = (*m3StubDepsProvider)(nil)
	_ deps.VulnChecker   = (*m3StubDepsProvider)(nil)
)

func (p *m3StubDepsProvider) ID() string          { return "stub" }
func (p *m3StubDepsProvider) DisplayName() string { return "Stub Build" }

func (p *m3StubDepsProvider) Detect(root string) ([]deps.ModuleDescriptor, bool) {
	manifest := filepath.Join(root, "stub.manifest")
	if _, err := os.Stat(manifest); err != nil {
		return nil, false
	}
	return []deps.ModuleDescriptor{
		{
			ProviderID:   "stub",
			DisplayName:  "Stub Build",
			Name:         p.modName,
			Version:      "1.0.0",
			RootDir:      root,
			ManifestPath: manifest,
		},
	}, true
}

func (p *m3StubDepsProvider) LoadGraph(_ context.Context, mod deps.ModuleDescriptor) (*deps.DependencyGraph, error) {
	return &deps.DependencyGraph{
		ProviderID: "stub",
		Module:     mod,
		Nodes: []*deps.DependencyNode{
			{
				ID:      p.depID,
				Name:    p.depID,
				Version: p.depVer,
				Direct:  true,
				Scope:   "direct",
			},
		},
	}, nil
}

func (p *m3StubDepsProvider) ExternalLibraries(_ context.Context, _ deps.ModuleDescriptor) ([]deps.ExternalLibRoot, error) {
	return nil, nil
}

func (p *m3StubDepsProvider) Actions(_ deps.ModuleDescriptor) []deps.BuildAction {
	return []deps.BuildAction{
		{ID: "reload", Label: "Reload Stub", Group: "sync"},
	}
}

func (p *m3StubDepsProvider) RunAction(_ context.Context, mod deps.ModuleDescriptor, actionID string, _ deps.ActionOpts, out io.Writer) error {
	_, err := fmt.Fprintf(out, "synced %s action=%s\n", mod.Name, actionID)
	return err
}

func (p *m3StubDepsProvider) CheckUpdates(_ context.Context, _ deps.ModuleDescriptor) ([]deps.OutdatedDep, error) {
	return []deps.OutdatedDep{
		{ID: p.depID, Current: p.depVer, Latest: p.latest, Direct: true},
	}, nil
}

func (p *m3StubDepsProvider) CheckVulns(_ context.Context, _ deps.ModuleDescriptor) ([]deps.VulnAlert, error) {
	return []deps.VulnAlert{
		{
			ID:           p.vulnID,
			Summary:      "vuln in " + p.modName,
			Module:       p.depID,
			FoundVersion: p.depVer,
			FixedVersion: p.latest,
		},
	}, nil
}

func TestRoutingServiceM3DepsDelegation(t *testing.T) {
	wsA := filepath.Join(t.TempDir(), "alpha")
	wsB := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(wsA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "stub.manifest"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "stub.manifest"), []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	engA, err := engine.New(wsA, "gui")
	if err != nil {
		t.Fatalf("engine A: %v", err)
	}
	t.Cleanup(func() { _ = engA.Close() })
	engA.RegisterDepsProvider(&m3StubDepsProvider{
		modName: "alpha-mod",
		depID:   "example.com/alpha-dep",
		depVer:  "v1.0.0",
		latest:  "v1.1.0",
		vulnID:  "GO-ALPHA-0001",
	})

	engB, err := engine.New(wsB, "gui")
	if err != nil {
		t.Fatalf("engine B: %v", err)
	}
	t.Cleanup(func() { _ = engB.Close() })
	engB.RegisterDepsProvider(&m3StubDepsProvider{
		modName: "beta-mod",
		depID:   "example.com/beta-dep",
		depVer:  "v2.0.0",
		latest:  "v2.1.0",
		vulnID:  "GO-BETA-0002",
	})

	reg := mcpserver.NewWindowRegistry()
	reg.Register(engA)
	reg.Register(engB)
	reg.MarkFocused(engA)

	router := mcpserver.NewRoutingService(reg, "", false)
	var _ engine.DepsController = router
	ctx := context.Background()

	// 1. Direct RoutingService calls: empty root routes to focused alpha; explicit root routes to beta.
	graphsA, err := router.DepsList(ctx, "", false)
	if err != nil || len(graphsA) != 1 || graphsA[0].Module.Name != "alpha-mod" {
		t.Fatalf("router.DepsList(default) = (%+v, %v), want alpha-mod", graphsA, err)
	}
	graphsB, err := router.DepsList(ctx, "beta", true)
	if err != nil || len(graphsB) != 1 || graphsB[0].Module.Name != "beta-mod" ||
		len(graphsB[0].Nodes) != 1 || graphsB[0].Nodes[0].LatestVersion != "v2.1.0" {
		t.Fatalf("router.DepsList(root=beta, updates=true) = (%+v, %v), want beta-mod with v2.1.0", graphsB, err)
	}
	syncB, err := router.DepsSync(ctx, wsB, "stub", "reload")
	if err != nil || !strings.Contains(syncB, "synced beta-mod action=reload") {
		t.Fatalf("router.DepsSync(wsB) = (%q, %v)", syncB, err)
	}
	vulnsB, err := router.DepsVulnCheck(ctx, "beta", "stub")
	if err != nil || len(vulnsB) != 1 || vulnsB[0].ID != "GO-BETA-0002" {
		t.Fatalf("router.DepsVulnCheck(root=beta) = (%+v, %v)", vulnsB, err)
	}

	// 2. End-to-end MCP tool delegation over RoutingService + workspace_select.
	srv := mcpserver.NewWithOptions(router, mcpserver.ServerOptions{
		Source:                 "builtin",
		SkipExternalPermission: true,
		Windows:                reg,
		SessionRouter:          router,
	})
	sess := connectInMemoryMCP(t, srv)

	// Pin session to beta; calls without root route to beta.
	res, txt := callMCPTool(t, sess, "workspace_select", map[string]any{"workspace": wsB})
	if res.IsError {
		t.Fatalf("workspace_select(beta) failed: %s", txt)
	}

	res, txt = callMCPTool(t, sess, "deps_list", nil)
	if res.IsError || !strings.Contains(txt, "beta-mod") || strings.Contains(txt, "alpha-mod") {
		t.Fatalf("deps_list on pinned beta mismatch: isErr=%v txt=%s", res.IsError, txt)
	}
	res, txt = callMCPTool(t, sess, "deps_sync", map[string]any{"provider_id": "stub"})
	if res.IsError || !strings.Contains(txt, "synced beta-mod action=reload") {
		t.Fatalf("deps_sync on pinned beta mismatch: isErr=%v txt=%q", res.IsError, txt)
	}
	res, txt = callMCPTool(t, sess, "deps_vulncheck", map[string]any{"provider_id": "stub"})
	if res.IsError || !strings.Contains(txt, "GO-BETA-0002") {
		t.Fatalf("deps_vulncheck on pinned beta mismatch: isErr=%v txt=%s", res.IsError, txt)
	}

	// Explicit root="alpha" or wsA routes to alpha even while beta is pinned!
	res, txt = callMCPTool(t, sess, "deps_list", map[string]any{"root": "alpha", "include_updates": true})
	if res.IsError || !strings.Contains(txt, "alpha-mod") || !strings.Contains(txt, "v1.1.0") {
		t.Fatalf("deps_list(root=alpha) while pinned to beta mismatch: isErr=%v txt=%s", res.IsError, txt)
	}
	res, txt = callMCPTool(t, sess, "deps_sync", map[string]any{"root": wsA, "provider_id": "stub", "action_id": "reload"})
	if res.IsError || !strings.Contains(txt, "synced alpha-mod action=reload") {
		t.Fatalf("deps_sync(root=wsA) while pinned to beta mismatch: isErr=%v txt=%q", res.IsError, txt)
	}
	res, txt = callMCPTool(t, sess, "deps_vulncheck", map[string]any{"root": "alpha", "provider_id": "stub"})
	if res.IsError || !strings.Contains(txt, "GO-ALPHA-0001") {
		t.Fatalf("deps_vulncheck(root=alpha) while pinned to beta mismatch: isErr=%v txt=%s", res.IsError, txt)
	}

	// Verify MCP activity was recorded on each target window respectively.
	hasTool := func(eng *engine.Engine, name string) bool {
		for _, rec := range eng.MCPActivity() {
			if rec.Tool == name {
				return true
			}
		}
		return false
	}
	for _, tool := range []string{"deps_list", "deps_sync", "deps_vulncheck"} {
		if !hasTool(engB, tool) {
			t.Fatalf("expected %s activity recorded on pinned window beta, got %+v", tool, engB.MCPActivity())
		}
		if !hasTool(engA, tool) {
			t.Fatalf("expected %s activity recorded on explicitly targeted window alpha, got %+v", tool, engA.MCPActivity())
		}
	}
}
