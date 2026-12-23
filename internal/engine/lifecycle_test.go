package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gode/internal/lsp"
)

// TestHelperLifecycleFakeLSPServer is spawned by lifecycle tests when
// GODE_LIFECYCLE_LSP_LOG is set. It logs every received LSP method+URI and
// optionally dumps >128 KiB to stderr to verify bounded stderr capture.
func TestHelperLifecycleFakeLSPServer(t *testing.T) {
	logPath := os.Getenv("GODE_LIFECYCLE_LSP_LOG")
	if logPath == "" {
		return
	}
	if os.Getenv("GODE_LIFECYCLE_LSP_SPAM_STDERR") == "1" {
		// Write 140 KiB of distinct markers to stderr to test 64 KiB tail cap.
		chunk := bytes.Repeat([]byte("A"), 1024)
		for i := 0; i < 139; i++ {
			_, _ = os.Stderr.Write(chunk)
		}
		_, _ = os.Stderr.WriteString("TAIL_MARKER_END\n")
	}

	logEvent := func(line string) {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}

	reader := bufio.NewReader(os.Stdin)
	writeResp := func(id json.RawMessage, result any) {
		rawRes, _ := json.Marshal(result)
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  json.RawMessage(rawRes),
		})
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(payload), payload)
	}

	for {
		contentLen := -1
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				os.Exit(0)
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				v := strings.TrimSpace(line[len("content-length:"):])
				if n, err := strconv.Atoi(v); err == nil {
					contentLen = n
				}
			}
		}
		if contentLen <= 0 {
			continue
		}
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(reader, body); err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			} `json:"params"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		if msg.Params.TextDocument.URI != "" {
			logEvent(msg.Method + " " + msg.Params.TextDocument.URI)
		} else {
			logEvent(msg.Method)
		}

		switch msg.Method {
		case "initialize":
			writeResp(msg.ID, map[string]any{"capabilities": map[string]any{}})
		case "shutdown":
			writeResp(msg.ID, nil)
		case "exit":
			os.Exit(0)
		default:
			if len(msg.ID) > 0 {
				writeResp(msg.ID, nil)
			}
		}
	}
}

func TestIsBinaryBytesAndLargeFileGuard(t *testing.T) {
	// Valid UTF-8 including CJK split across the 8 KiB probe boundary must NOT be binary.
	prefix := strings.Repeat("a", binaryProbeBytes-1) + "中文测试\n"
	if IsBinaryBytes([]byte(prefix)) {
		t.Fatalf("expected valid UTF-8 crossing 8 KiB boundary to be non-binary")
	}
	if !IsBinaryBytes([]byte("hello\x00world")) {
		t.Fatalf("expected NUL byte payload to be classified binary")
	}
	ctrl := bytes.Repeat([]byte{0x01, 0x02, 0x03, 0x04}, 64)
	if !IsBinaryBytes(ctrl) {
		t.Fatalf("expected control-byte payload to be classified binary")
	}

	ws := t.TempDir()
	binPath := filepath.Join(ws, "image.dat")
	_ = os.WriteFile(binPath, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}, 0o644)

	largePath := filepath.Join(ws, "huge.go")
	largeContent := "package huge\n" + strings.Repeat("// padding line for large file test\n", (MaxLSPFileBytes/36)+50)
	_ = os.WriteFile(largePath, []byte(largeContent), 0o644)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// Binary file opens safely with BinaryFile=true and refuses text edits.
	binDoc, err := eng.GetOrOpenDocument(binPath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(binary): %v", err)
	}
	if !binDoc.BinaryFile {
		t.Fatalf("expected BinaryFile=true for binary file")
	}
	if _, err := eng.EditFile(context.Background(), EditRequest{Path: binPath, FullFile: true, NewText: "x"}); err == nil {
		t.Fatalf("expected EditFile to reject binary file")
	}

	// Large file opens safely with LargeFile=true and readable content.
	largeDoc, err := eng.GetOrOpenDocument(largePath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(large): %v", err)
	}
	if !largeDoc.LargeFile || largeDoc.BinaryFile {
		t.Fatalf("expected LargeFile=true, BinaryFile=false, got Large=%v Binary=%v", largeDoc.LargeFile, largeDoc.BinaryFile)
	}
	if largeDoc.SizeBytes <= MaxLSPFileBytes {
		t.Fatalf("expected SizeBytes > MaxLSPFileBytes, got %d", largeDoc.SizeBytes)
	}
	rd, err := eng.ReadFile(context.Background(), largePath, 1, 1)
	if err != nil {
		t.Fatalf("ReadFile(large): %v", err)
	}
	if !rd.LargeFile || rd.Content != "package huge" {
		t.Fatalf("unexpected ReadResult for large file: LargeFile=%v Content=%q", rd.LargeFile, rd.Content)
	}
}

func TestDocumentLifecycleLSPSkipAndGracefulShutdown(t *testing.T) {
	ws := t.TempDir()
	logPath := filepath.Join(ws, "lsp.log")
	smallPath := filepath.Join(ws, "small.go")
	largePath := filepath.Join(ws, "large.go")
	binPath := filepath.Join(ws, "bin.go")
	dirFile := filepath.Join(ws, "sub", "item.go")
	_ = os.MkdirAll(filepath.Dir(dirFile), 0o755)

	_ = os.WriteFile(smallPath, []byte("package demo\n"), 0o644)
	_ = os.WriteFile(dirFile, []byte("package sub\n"), 0o644)
	_ = os.WriteFile(binPath, []byte{0x00, 0x01, 0x02, 0x03}, 0o644)
	_ = os.WriteFile(largePath, []byte("package demo\n"+strings.Repeat("x", MaxLSPFileBytes+128)), 0o644)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("GODE_LIFECYCLE_LSP_LOG", logPath)
	t.Setenv("GODE_LIFECYCLE_LSP_SPAM_STDERR", "1")

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := lsp.ServerConfig{
		Name:       "fake-go",
		Command:    exe,
		Args:       []string{"-test.run=^TestHelperLifecycleFakeLSPServer$"},
		LanguageID: "go",
	}
	if err := eng.StartLSP(ctx, cfg); err != nil {
		t.Fatalf("StartLSP: %v", err)
	}
	t.Setenv("GODE_LIFECYCLE_LSP_LOG", "")
	t.Setenv("GODE_LIFECYCLE_LSP_SPAM_STDERR", "")

	// Verify bounded stderr on the LSP client (140 KiB written -> capped at <= 64 KiB, retaining tail).
	client := eng.getLSPForLang("go")
	if client == nil {
		t.Fatalf("expected active go LSP client")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(client.Stderr(), "TAIL_MARKER_END") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stderrStr := client.Stderr()
	if len(stderrStr) > 64<<10 {
		t.Fatalf("expected LSP stderr capped at 64 KiB, got %d bytes", len(stderrStr))
	}
	if !strings.Contains(stderrStr, "TAIL_MARKER_END") {
		t.Fatalf("expected bounded stderr buffer to keep trailing marker")
	}

	// Open small, large, binary, and nested dir files.
	if _, err := eng.GetOrOpenDocument(smallPath); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.GetOrOpenDocument(largePath); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.GetOrOpenDocument(binPath); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.GetOrOpenDocument(dirFile); err != nil {
		t.Fatal(err)
	}

	// CloseDocument on small.go -> must remove from e.docs & send didClose.
	eng.CloseDocument(smallPath)
	eng.mu.RLock()
	_, stillOpen := eng.docs[filepath.Clean(smallPath)]
	eng.mu.RUnlock()
	if stillOpen {
		t.Fatalf("expected small.go removed from e.docs after CloseDocument")
	}

	// Rename directory sub -> sub2 -> must send didClose for old URI and didOpen for new URI.
	if _, err := eng.RenamePath("sub", "sub2"); err != nil {
		t.Fatalf("RenamePath dir: %v", err)
	}
	// Delete directory sub2 -> must close open doc via CloseDocument and send didClose.
	if err := eng.DeletePath("sub2"); err != nil {
		t.Fatalf("DeletePath dir: %v", err)
	}
	eng.mu.RLock()
	_, sub2StillOpen := eng.docs[filepath.Clean(filepath.Join(ws, "sub2", "item.go"))]
	eng.mu.RUnlock()
	if sub2StillOpen {
		t.Fatalf("expected sub2/item.go closed after DeletePath")
	}

	// Close engine -> must send LSP shutdown + exit!
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read lsp log: %v", err)
	}
	logText := string(rawLog)

	smallURI := lsp.PathToURI(filepath.Clean(smallPath))
	largeURI := lsp.PathToURI(filepath.Clean(largePath))
	binURI := lsp.PathToURI(filepath.Clean(binPath))
	subURI := lsp.PathToURI(filepath.Clean(dirFile))
	sub2URI := lsp.PathToURI(filepath.Clean(filepath.Join(ws, "sub2", "item.go")))

	if !strings.Contains(logText, "textDocument/didOpen "+smallURI) {
		t.Fatalf("expected didOpen for small.go, log:\n%s", logText)
	}
	if !strings.Contains(logText, "textDocument/didClose "+smallURI) {
		t.Fatalf("expected didClose for small.go, log:\n%s", logText)
	}
	if strings.Contains(logText, "textDocument/didOpen "+largeURI) {
		t.Fatalf("expected large.go (>2 MiB) to SKIP didOpen, log:\n%s", logText)
	}
	if strings.Contains(logText, "textDocument/didOpen "+binURI) {
		t.Fatalf("expected binary file to SKIP didOpen, log:\n%s", logText)
	}
	if !strings.Contains(logText, "textDocument/didClose "+subURI) {
		t.Fatalf("expected didClose for sub/item.go on dir rename, log:\n%s", logText)
	}
	if !strings.Contains(logText, "textDocument/didOpen "+sub2URI) || !strings.Contains(logText, "textDocument/didClose "+sub2URI) {
		t.Fatalf("expected didOpen + didClose for sub2/item.go across rename & delete, log:\n%s", logText)
	}
	shutdownIdx := strings.Index(logText, "\nshutdown\n")
	exitIdx := strings.Index(logText, "\nexit\n")
	if shutdownIdx < 0 || exitIdx < 0 || shutdownIdx >= exitIdx {
		t.Fatalf("expected LSP shutdown before exit on Close(), log:\n%s", logText)
	}
}

func TestWatcherDetectsLinkedGitWorktreeChanges(t *testing.T) {
	base := t.TempDir()
	mainGit := filepath.Join(base, "main-repo", ".git")
	wtGitDir := filepath.Join(mainGit, "worktrees", "wt1")
	wtRoot := filepath.Join(base, "wt1")

	if err := os.MkdirAll(filepath.Join(mainGit, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/feat\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644)
	_ = os.WriteFile(filepath.Join(mainGit, "refs", "heads", "feat"), []byte("1111111111111111111111111111111111111111\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtRoot, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644)

	gitDir, commonDir, isLinked := resolveGitDirs(wtRoot)
	if !isLinked || gitDir != filepath.Clean(wtGitDir) || commonDir != filepath.Clean(mainGit) {
		t.Fatalf("resolveGitDirs = (%q, %q, %v), want (%q, %q, true)", gitDir, commonDir, isLinked, wtGitDir, mainGit)
	}

	eng, err := New(wtRoot, "gui")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	var mu sync.Mutex
	gitChanges := 0
	eng.SetWorkspaceChangeHook(func(ch WorkspaceChange) {
		if ch.GitChanged {
			mu.Lock()
			gitChanges++
			mu.Unlock()
		}
	})
	eng.StartWatcher(50 * time.Millisecond)

	// The watcher takes its baseline in the background, so a change made too
	// early on a busy machine is part of it. Keep switching the linked HEAD.
	branches := []string{"main", "feat"}
	deadline := time.Now().Add(10 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		if i%10 == 0 {
			head := "ref: refs/heads/" + branches[i/10%2] + "\n"
			if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte(head), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mu.Lock()
		n := gitChanges
		mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("expected watcher to report GitChanged when linked worktree gitdir/HEAD changed")
}

func TestApplyCodeActionViaService(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "hello.go")
	_ = os.WriteFile(p, []byte("package demo\n\nfunc Hello() string {\n\treturn \"old\"\n}\n"), 0o644)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	action := CodeActionInfo{
		Title: "Replace old with new",
		Kind:  "quickfix",
		Edit: &lsp.WorkspaceEdit{
			Changes: map[string][]lsp.TextEdit{
				lsp.PathToURI(p): {
					{
						Range: lsp.Range{
							Start: lsp.Position{Line: 3, Character: 8},
							End:   lsp.Position{Line: 3, Character: 13},
						},
						NewText: `"new"`,
					},
				},
			},
		},
	}

	touched, err := ApplyCodeActionViaService(context.Background(), eng, action)
	if err != nil {
		t.Fatalf("ApplyCodeActionViaService: %v", err)
	}
	if len(touched) != 1 || touched[0] != "hello.go" {
		t.Fatalf("expected touched [hello.go], got %v", touched)
	}
	rd, err := eng.ReadFile(context.Background(), p, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rd.Content, `return "new"`) {
		t.Fatalf("expected applied edit in buffer, got:\n%s", rd.Content)
	}
	if !eng.IsAgentEdited(p) {
		t.Fatalf("expected ApplyCodeActionViaService to route through EditFile and mark agent edited")
	}
}

func TestIdleLSPReapAndLazyRestart(t *testing.T) {
	ws := t.TempDir()
	logPath := filepath.Join(ws, "idle-lsp.log")
	goFile := filepath.Join(ws, "main.go")
	_ = os.WriteFile(goFile, []byte("package main\nfunc main() {}\n"), 0o644)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODE_LIFECYCLE_LSP_LOG", logPath)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	eng.SetLSPIdleTimeout(120 * time.Millisecond)
	eng.ConfigureLSPs([]lsp.ServerConfig{{
		Name:       "fake-go",
		Command:    exe,
		Args:       []string{"-test.run=^TestHelperLifecycleFakeLSPServer$"},
		LanguageID: "go",
	}})
	eng.SetAutoStartLSP(true)

	// Opening a Go file lazily starts the configured LSP.
	if _, err := eng.GetOrOpenDocument(goFile); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if eng.getLSPForLang("go") != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if eng.getLSPForLang("go") == nil {
		t.Fatalf("expected lazy LSP start on GetOrOpenDocument")
	}

	// Closing the last Go file triggers idle reap back to "idle".
	eng.CloseDocument(goFile)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, status := eng.LSPStatusForLanguage("go")
		if eng.getLSPForLang("go") == nil && status == "idle" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, status := eng.LSPStatusForLanguage("go"); eng.getLSPForLang("go") != nil || status != "idle" {
		t.Fatalf("expected idle LSP to be reaped back to idle, got status=%q active=%v", status, eng.getLSPForLang("go") != nil)
	}

	// Reopening the Go file automatically restarts the LSP cleanly.
	if _, err := eng.GetOrOpenDocument(goFile); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if eng.getLSPForLang("go") != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if eng.getLSPForLang("go") == nil {
		t.Fatalf("expected idle-reaped LSP to lazily restart when Go file reopened")
	}
}
