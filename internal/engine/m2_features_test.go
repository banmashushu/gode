package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/dap"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

// TestHelperM2FakeLSPServer is a lightweight in-process-spawnable JSON-RPC 2.0
// LSP server for deterministic testing of M2 engine features (viewport-lazy
// interface gutter queries, negative caching, and completion merging).
func TestHelperM2FakeLSPServer(t *testing.T) {
	if os.Getenv("GODE_M2_FAKE_LSP") == "" {
		return
	}
	logPath := os.Getenv("GODE_M2_LSP_LOG")
	logLine := func(s string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintln(f, s)
		_ = f.Close()
	}

	// Read optional implementation mapping file: "<line0>" -> []lsp.Location
	implMapPath := os.Getenv("GODE_M2_IMPL_MAP")
	implByLine := make(map[int][]lsp.Location)
	if implMapPath != "" {
		if raw, err := os.ReadFile(implMapPath); err == nil {
			var decoded map[string][]lsp.Location
			if json.Unmarshal(raw, &decoded) == nil {
				for k, v := range decoded {
					if ln, err := strconv.Atoi(k); err == nil {
						implByLine[ln] = v
					}
				}
			}
		}
	}

	compItemsPath := os.Getenv("GODE_M2_COMP_ITEMS")
	var compItems []lsp.CompletionItem
	if compItemsPath != "" {
		if raw, err := os.ReadFile(compItemsPath); err == nil {
			_ = json.Unmarshal(raw, &compItems)
		}
	}

	reader := bufio.NewReader(os.Stdin)
	var writeMu sync.Mutex
	writeResp := func(id json.RawMessage, result any) {
		rawRes, _ := json.Marshal(result)
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  json.RawMessage(rawRes),
		})
		writeMu.Lock()
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(payload), payload)
		writeMu.Unlock()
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
				n, err := strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
				if err == nil {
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
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		switch msg.Method {
		case "initialize":
			writeResp(msg.ID, map[string]any{
				"capabilities": map[string]any{
					"textDocumentSync":       1,
					"implementationProvider": true,
					"completionProvider":     map[string]any{"triggerCharacters": []string{"."}},
				},
			})
		case "shutdown":
			writeResp(msg.ID, nil)
		case "exit":
			os.Exit(0)
		case "textDocument/implementation":
			var p struct {
				TextDocument lsp.TextDocumentIdentifier `json:"textDocument"`
				Position     lsp.Position               `json:"position"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logLine(fmt.Sprintf("impl:%d:%d", p.Position.Line, p.Position.Character))
			locs := implByLine[p.Position.Line]
			if locs == nil {
				locs = []lsp.Location{}
			}
			writeResp(msg.ID, locs)
		case "textDocument/completion":
			var p struct {
				TextDocument lsp.TextDocumentIdentifier `json:"textDocument"`
				Position     lsp.Position               `json:"position"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logLine(fmt.Sprintf("comp:%d:%d", p.Position.Line, p.Position.Character))
			writeResp(msg.ID, map[string]any{
				"isIncomplete": false,
				"items":        compItems,
			})
		default:
			if len(msg.ID) > 0 {
				writeResp(msg.ID, nil)
			}
		}
	}
}

func startM2FakeLSPEngine(t *testing.T, files map[string]string, implByLine map[int][]lsp.Location, compItems []lsp.CompletionItem) (*Engine, string, string) {
	t.Helper()
	ws := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(ws, "m2-fake-lsp.log")
	implMapPath := filepath.Join(ws, "m2-impl-map.json")
	if implByLine != nil {
		encoded := make(map[string][]lsp.Location, len(implByLine))
		for k, v := range implByLine {
			encoded[strconv.Itoa(k)] = v
		}
		raw, err := json.Marshal(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(implMapPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compItemsPath := filepath.Join(ws, "m2-comp-items.json")
	if compItems != nil {
		raw, err := json.Marshal(compItems)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(compItemsPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("GODE_M2_FAKE_LSP", "1")
	t.Setenv("GODE_M2_LSP_LOG", logPath)
	t.Setenv("GODE_M2_IMPL_MAP", implMapPath)
	t.Setenv("GODE_M2_COMP_ITEMS", compItemsPath)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	cfg := lsp.ServerConfig{
		Name:        "fake-gopls-m2",
		Command:     exe,
		Args:        []string{"-test.run=^TestHelperM2FakeLSPServer$"},
		LanguageID:  "go",
		LanguageIDs: []string{"go", "go.mod", "go.work"},
		Extensions:  []string{".go", ".mod", ".work"},
	}
	eng.ConfigureLSPs([]lsp.ServerConfig{cfg})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := eng.StartLSP(ctx, cfg); err != nil {
		t.Fatalf("StartLSP: %v", err)
	}
	return eng, ws, logPath
}

func newM2TestEngine(t *testing.T, files map[string]string) (*Engine, string) {
	t.Helper()
	ws := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, ws
}

func TestCompleteAndLookupPostfixCandidate(t *testing.T) {
	src := "package main\n\nfunc run() error {\n\tsave().err\n\treturn nil\n}\n"
	eng, ws := newM2TestEngine(t, map[string]string{
		"main.go": src,
	})
	doc, err := eng.GetOrOpenDocument(filepath.Join(ws, "main.go"))
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}

	// Offset right at the end of `save().err`.
	offset := strings.Index(src, "save().err") + len("save().err")
	ver := doc.Buffer.Version()

	// Even with gopls completely offline, Complete must return Postfix candidates!
	items, err := eng.Complete(context.Background(), doc, offset)
	if err != nil {
		t.Fatalf("Complete offline with postfix: unexpected err=%v", err)
	}
	if len(items) == 0 {
		t.Fatalf("expected postfix completion items, got empty")
	}

	var errItem *editor.Completion
	for i := range items {
		if items[i].Label == "err" && strings.HasPrefix(items[i].Detail, "postfix ·") {
			errItem = &items[i]
			break
		}
	}
	if errItem == nil {
		t.Fatalf("expected postfix 'err' completion item, got %+v", items)
	}
	if errItem.Kind != editor.CompletionSnippet || errItem.Insert != "err" {
		t.Fatalf("unexpected postfix item fields: %+v", *errItem)
	}

	// Lookup with matching (absPath, docVer, label, detail) succeeds.
	cand, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver, errItem.Label, errItem.Detail)
	if !ok {
		t.Fatalf("LookupPostfixCandidate failed for valid postfix item")
	}
	if cand.ID != "err" || !strings.Contains(cand.RenderedText, "if err := save(); err != nil") {
		t.Fatalf("unexpected postfix candidate: %+v", cand)
	}

	// Real struct field named `err` (Detail is "error" or "", NOT "postfix ·...") must NEVER match.
	if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver, "err", "error"); ok {
		t.Fatalf("real struct field Detail='error' must NOT match postfix candidate")
	}
	if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver, "err", ""); ok {
		t.Fatalf("empty Detail must NOT match postfix candidate")
	}
	if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver, "len", "int"); ok {
		t.Fatalf("real field 'len' with Detail='int' must NOT match postfix candidate")
	}

	// Stale docVer must reject cleanly.
	if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver+1, errItem.Label, errItem.Detail); ok {
		t.Fatalf("stale/mismatched docVer must NOT match postfix candidate")
	}

	// Mutating the buffer bumps doc.Buffer.Version(), so old cached ver rejects new buffer ver.
	doc.Buffer.EditRemote(editor.Edit{Start: doc.Buffer.Len(), End: doc.Buffer.Len(), Text: "\n"})
	newVer := doc.Buffer.Version()
	if newVer == ver {
		t.Fatalf("expected buffer version to advance after edit")
	}
	if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, newVer, errItem.Label, errItem.Detail); ok {
		t.Fatalf("LookupPostfixCandidate with newer uncached docVer must return false")
	}

	// When no postfix matches and LSP is offline, Complete still returns the LSP not-ready error.
	noPostfixOff := strings.Index(src, "return nil")
	if _, err := eng.Complete(context.Background(), doc, noPostfixOff); err == nil {
		t.Fatalf("expected LSP not-ready error when no postfix matches and LSP is offline")
	}
}

func TestCompleteMergesLSPAndPostfixWithDisambiguation(t *testing.T) {
	src := "package main\n\ntype S struct { err error }\n\nfunc run(s S) error {\n\ts.err\n\treturn nil\n}\n"
	lspComp := []lsp.CompletionItem{
		{
			Label:      "err",
			Detail:     "error",
			Kind:       5, // Field
			InsertText: "err",
		},
	}
	eng, ws, _ := startM2FakeLSPEngine(t, map[string]string{"main.go": src}, nil, lspComp)
	doc, err := eng.GetOrOpenDocument(filepath.Join(ws, "main.go"))
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}

	offset := strings.Index(src, "s.err") + len("s.err")
	ver := doc.Buffer.Version()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	items, err := eng.Complete(ctx, doc, offset)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(items) < 2 {
		t.Fatalf("expected both LSP field 'err' and postfix 'err', got %+v", items)
	}
	// Real struct field from LSP stays first; postfix template is appended with distinct Detail.
	if items[0].Label != "err" || items[0].Detail != "error" {
		t.Fatalf("expected real struct field first, got %+v", items[0])
	}
	if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver, items[0].Label, items[0].Detail); ok {
		t.Fatalf("LSP struct field item must NOT be identified as postfix")
	}

	foundPostfix := false
	for _, it := range items[1:] {
		if it.Label == "err" && strings.HasPrefix(it.Detail, "postfix ·") {
			foundPostfix = true
			if _, ok := eng.LookupPostfixCandidate(doc.AbsPath, ver, it.Label, it.Detail); !ok {
				t.Fatalf("expected postfix item to resolve via LookupPostfixCandidate")
			}
		}
	}
	if !foundPostfix {
		t.Fatalf("expected postfix 'err' in merged completion list, got %+v", items)
	}
}

func TestEnsureImportForGoFile(t *testing.T) {
	tests := []struct {
		name        string
		initial     string
		importPath  string
		wantAdded   bool
		wantContain []string
	}{
		{
			name:        "no_import_block",
			initial:     "package main\n\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n",
			importPath:  "fmt",
			wantAdded:   true,
			wantContain: []string{"package main\n\nimport \"fmt\"\n\nfunc main()"},
		},
		{
			name:        "no_import_block_compact",
			initial:     "package main\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   true,
			wantContain: []string{"package main\n\nimport \"fmt\"\n\nfunc main() {}"},
		},
		{
			name:        "single_import_converts_to_grouped_sorted",
			initial:     "package main\n\nimport \"os\"\n\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   true,
			wantContain: []string{"import (\n\t\"fmt\"\n\t\"os\"\n)"},
		},
		{
			name:        "single_third_party_import_splits_group",
			initial:     "package main\n\nimport \"github.com/example/pkg\"\n\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   true,
			wantContain: []string{"import (\n\t\"fmt\"\n\n\t\"github.com/example/pkg\"\n)"},
		},
		{
			name:        "grouped_import_inserts_stdlib_sorted",
			initial:     "package main\n\nimport (\n\t\"os\"\n\t\"strings\"\n)\n\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   true,
			wantContain: []string{"import (\n\t\"fmt\"\n\t\"os\"\n\t\"strings\"\n)"},
		},
		{
			name:        "grouped_import_appends_stdlib_before_third_party",
			initial:     "package main\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/example/pkg\"\n)\n\nfunc main() {}\n",
			importPath:  "testing",
			wantAdded:   true,
			wantContain: []string{"import (\n\t\"fmt\"\n\t\"testing\"\n\n\t\"github.com/example/pkg\"\n)"},
		},
		{
			name:        "grouped_import_appends_third_party_group",
			initial:     "package main\n\nimport (\n\t\"testing\"\n)\n\nfunc TestX(t *testing.T) {}\n",
			importPath:  "github.com/stretchr/testify/require",
			wantAdded:   true,
			wantContain: []string{"import (\n\t\"testing\"\n\n\t\"github.com/stretchr/testify/require\"\n)"},
		},
		{
			name:        "empty_grouped_import",
			initial:     "package main\n\nimport ()\n\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   true,
			wantContain: []string{"import (\n\t\"fmt\"\n)"},
		},
		{
			name:        "already_imported_single_idempotent",
			initial:     "package main\n\nimport \"fmt\"\n\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   false,
			wantContain: []string{"import \"fmt\""},
		},
		{
			name:        "already_imported_grouped_idempotent",
			initial:     "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() {}\n",
			importPath:  "fmt",
			wantAdded:   false,
			wantContain: []string{"\"fmt\"", "\"os\""},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, ws := newM2TestEngine(t, map[string]string{
				"main.go": tc.initial,
			})
			doc, err := eng.GetOrOpenDocument(filepath.Join(ws, "main.go"))
			if err != nil {
				t.Fatalf("GetOrOpenDocument: %v", err)
			}
			verBefore := doc.Buffer.Version()

			added, err := eng.EnsureImportForGoFile(context.Background(), doc, tc.importPath)
			if err != nil {
				t.Fatalf("EnsureImportForGoFile: %v", err)
			}
			if added != tc.wantAdded {
				t.Fatalf("added = %v, want %v; content:\n%s", added, tc.wantAdded, doc.Buffer.String())
			}

			got := doc.Buffer.String()
			for _, sub := range tc.wantContain {
				if !strings.Contains(got, sub) {
					t.Fatalf("result missing %q:\n%s", sub, got)
				}
			}

			// Resulting source must parse as valid Go syntax.
			fset := token.NewFileSet()
			if _, parseErr := parser.ParseFile(fset, "main.go", got, parser.ImportsOnly); parseErr != nil {
				t.Fatalf("generated Go imports do not parse: %v\n%s", parseErr, got)
			}

			// Second invocation must always be idempotent and leave Buffer.Version unchanged.
			verAfterFirst := doc.Buffer.Version()
			if !tc.wantAdded && verAfterFirst != verBefore {
				t.Fatalf("expected version unchanged when not added, got %d -> %d", verBefore, verAfterFirst)
			}
			added2, err := eng.EnsureImportForGoFile(context.Background(), doc, tc.importPath)
			if err != nil {
				t.Fatalf("second EnsureImportForGoFile: %v", err)
			}
			if added2 {
				t.Fatalf("second EnsureImportForGoFile should be idempotent (added=false)")
			}
			if doc.Buffer.Version() != verAfterFirst {
				t.Fatalf("idempotent call must not edit buffer")
			}
		})
	}

	// Non-Go document returns (false, nil).
	eng, ws := newM2TestEngine(t, map[string]string{"notes.txt": "hello\n"})
	txtDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if added, err := eng.EnsureImportForGoFile(context.Background(), txtDoc, "fmt"); err != nil || added {
		t.Fatalf("non-Go EnsureImportForGoFile = (%v, %v), want (false, nil)", added, err)
	}
}

func TestQueryInterfaceGutterMarksSkipsLargeAndNonGoFiles(t *testing.T) {
	var bigBuf strings.Builder
	bigBuf.WriteString("package big\n\ntype Runner interface {\n\tRun()\n}\n")
	for i := 0; i < MaxIfaceGutterFileLines+10; i++ {
		bigBuf.WriteString("// padding line\n")
	}

	eng, ws, logPath := startM2FakeLSPEngine(t, map[string]string{
		"big.go":   bigBuf.String(),
		"notes.md": "# Title\n",
	}, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Go file exceeding MaxIfaceGutterFileLines degrades cleanly to (nil, nil) with zero LSP queries.
	bigDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "big.go"))
	if err != nil {
		t.Fatal(err)
	}
	if bigDoc.Buffer.LineCount() <= MaxIfaceGutterFileLines {
		t.Fatalf("test fixture line count %d should exceed %d", bigDoc.Buffer.LineCount(), MaxIfaceGutterFileLines)
	}
	marks, err := eng.QueryInterfaceGutterMarks(ctx, bigDoc, 0, 20)
	if err != nil || marks != nil {
		t.Fatalf("large Go file QueryInterfaceGutterMarks = (%v, %v), want (nil, nil)", marks, err)
	}

	// 2. Non-Go file returns (nil, nil).
	mdDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "notes.md"))
	if err != nil {
		t.Fatal(err)
	}
	marks, err = eng.QueryInterfaceGutterMarks(ctx, mdDoc, 0, 10)
	if err != nil || marks != nil {
		t.Fatalf("non-Go file QueryInterfaceGutterMarks = (%v, %v), want (nil, nil)", marks, err)
	}

	// 3. Nil document returns (nil, nil).
	if marks, err := eng.QueryInterfaceGutterMarks(ctx, nil, 0, 10); err != nil || marks != nil {
		t.Fatalf("nil doc QueryInterfaceGutterMarks = (%v, %v), want (nil, nil)", marks, err)
	}

	// Confirm fake LSP received no implementation requests for skipped files.
	if data, err := os.ReadFile(logPath); err == nil && strings.Contains(string(data), "impl:") {
		t.Fatalf("expected zero LSP implementation calls for skipped files, log:\n%s", string(data))
	}

	// 4. Go file with no active LSP returns (nil, nil).
	offlineEng, offlineWS := newM2TestEngine(t, map[string]string{
		"small.go": "package s\ntype R interface { Read() }\n",
	})
	smallDoc, err := offlineEng.GetOrOpenDocument(filepath.Join(offlineWS, "small.go"))
	if err != nil {
		t.Fatal(err)
	}
	if marks, err := offlineEng.QueryInterfaceGutterMarks(ctx, smallDoc, 0, 10); err != nil || marks != nil {
		t.Fatalf("offline LSP QueryInterfaceGutterMarks = (%v, %v), want (nil, nil)", marks, err)
	}
}

func TestQueryInterfaceGutterMarksViewportLazyAndCaching(t *testing.T) {
	// Build a Go file with declarations near the top (lines 2..12) and far below (line ~120).
	var sb strings.Builder
	sb.WriteString("package demo\n\n")                              // lines 0, 1
	sb.WriteString("type Greeter interface {\n")                    // line 2
	sb.WriteString("\tGreet() string\n")                            // line 3
	sb.WriteString("}\n\n")                                         // lines 4, 5
	sb.WriteString("type Bot struct{}\n\n")                         // lines 6, 7
	sb.WriteString("func (Bot) Greet() string { return \"\" }\n\n") // lines 8, 9
	sb.WriteString("type Lonely struct{}\n")                        // line 10 (no implementations -> negative cache)
	for i := 11; i < 120; i++ {
		sb.WriteString("// spacer\n")
	}
	sb.WriteString("type FarIface interface {\n") // line 120
	sb.WriteString("\tPing()\n")                  // line 121
	sb.WriteString("}\n")                         // line 122

	// Prepare workspace directory first via startM2FakeLSPEngine; we need URIs referencing ws,
	// so create files, compute URIs, then configure impl map.
	ws := t.TempDir()
	mainPath := filepath.Join(ws, "demo.go")
	if err := os.WriteFile(mainPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	implPath := filepath.Join(ws, "far_impl.go")
	if err := os.WriteFile(implPath, []byte("package demo\n\ntype FarImpl struct{}\nfunc (FarImpl) Ping() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mainURI := lsp.PathToURI(mainPath)
	implURI := lsp.PathToURI(implPath)
	implByLine := map[int][]lsp.Location{
		// Greeter (line 2) -> self + Bot (line 6)
		2: {
			{URI: mainURI, Range: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}}},
			{URI: mainURI, Range: lsp.Range{Start: lsp.Position{Line: 6, Character: 5}}},
		},
		// Greeter.Greet (line 3) -> Bot.Greet (line 8)
		3: {
			{URI: mainURI, Range: lsp.Range{Start: lsp.Position{Line: 8, Character: 11}}},
		},
		// Bot (line 6) -> Greeter (line 2)
		6: {
			{URI: mainURI, Range: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}}},
		},
		// Bot.Greet (line 8) -> Greeter.Greet (line 3)
		8: {
			{URI: mainURI, Range: lsp.Range{Start: lsp.Position{Line: 3, Character: 1}}},
		},
		// Lonely (line 10) -> empty (negative cache test)
		10: {},
		// FarIface (line 120) -> FarImpl (line 2 in far_impl.go)
		120: {
			{URI: implURI, Range: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}}},
		},
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(ws, "m2-gutter.log")
	implMapPath := filepath.Join(ws, "m2-gutter-map.json")
	encoded := make(map[string][]lsp.Location, len(implByLine))
	for k, v := range implByLine {
		encoded[strconv.Itoa(k)] = v
	}
	rawMap, err := json.Marshal(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(implMapPath, rawMap, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GODE_M2_FAKE_LSP", "1")
	t.Setenv("GODE_M2_LSP_LOG", logPath)
	t.Setenv("GODE_M2_IMPL_MAP", implMapPath)
	t.Setenv("GODE_M2_COMP_ITEMS", "")

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	cfg := lsp.ServerConfig{
		Name:        "fake-gopls-gutter",
		Command:     exe,
		Args:        []string{"-test.run=^TestHelperM2FakeLSPServer$"},
		LanguageID:  "go",
		LanguageIDs: []string{"go"},
		Extensions:  []string{".go"},
	}
	eng.ConfigureLSPs([]lsp.ServerConfig{cfg})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := eng.StartLSP(ctx, cfg); err != nil {
		t.Fatalf("StartLSP: %v", err)
	}

	doc, err := eng.GetOrOpenDocument(mainPath)
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: Query top viewport [0, 12] (expanded to [0, 37]) — must NOT query line 120.
	marks, err := eng.QueryInterfaceGutterMarks(ctx, doc, 0, 12)
	if err != nil {
		t.Fatalf("QueryInterfaceGutterMarks top: %v", err)
	}
	if m, ok := marks[2]; !ok || m.Direction != "down" || m.Symbol != "Greeter" || m.Count != 1 {
		t.Fatalf("line 2 Greeter mark mismatch: ok=%v mark=%+v", ok, m)
	}
	if m, ok := marks[3]; !ok || m.Direction != "down" || m.Symbol != "Greet" || m.Count != 1 {
		t.Fatalf("line 3 Greeter.Greet mark mismatch: ok=%v mark=%+v", ok, m)
	}
	if m, ok := marks[6]; !ok || m.Direction != "up" || m.Symbol != "Bot" || m.Count != 1 {
		t.Fatalf("line 6 Bot mark mismatch: ok=%v mark=%+v", ok, m)
	}
	if m, ok := marks[8]; !ok || m.Direction != "up" || m.Symbol != "Greet" || m.Count != 1 {
		t.Fatalf("line 8 Bot.Greet mark mismatch: ok=%v mark=%+v", ok, m)
	}
	if _, ok := marks[10]; ok {
		t.Fatalf("line 10 Lonely should not have a gutter mark")
	}
	if _, ok := marks[120]; ok {
		t.Fatalf("line 120 FarIface is outside top viewport and should not be queried yet")
	}

	logBytes1, _ := os.ReadFile(logPath)
	logLines1 := strings.Split(strings.TrimSpace(string(logBytes1)), "\n")
	if strings.Contains(string(logBytes1), "impl:120:") {
		t.Fatalf("viewport-lazy query must not query out-of-viewport line 120; log:\n%s", string(logBytes1))
	}

	// Step 2: Re-querying top viewport must hit positive & negative cache with ZERO new LSP calls!
	marks2, err := eng.QueryInterfaceGutterMarks(ctx, doc, 0, 12)
	if err != nil {
		t.Fatalf("QueryInterfaceGutterMarks cached: %v", err)
	}
	if len(marks2) != len(marks) {
		t.Fatalf("cached snapshot size = %d, want %d", len(marks2), len(marks))
	}
	logBytes2, _ := os.ReadFile(logPath)
	logLines2 := strings.Split(strings.TrimSpace(string(logBytes2)), "\n")
	if len(logLines2) != len(logLines1) {
		t.Fatalf("expected 0 new LSP queries on cached viewport (including negative line 10), got %d -> %d", len(logLines1), len(logLines2))
	}

	// Step 3: Scrolling down to [115, 130] queries line 120 and returns ALL cached non-empty marks!
	marks3, err := eng.QueryInterfaceGutterMarks(ctx, doc, 115, 130)
	if err != nil {
		t.Fatalf("QueryInterfaceGutterMarks bottom: %v", err)
	}
	if m, ok := marks3[120]; !ok || m.Direction != "down" || m.Symbol != "FarIface" || m.Count != 1 {
		t.Fatalf("line 120 FarIface mark mismatch: ok=%v mark=%+v", ok, m)
	}
	if _, ok := marks3[2]; !ok {
		t.Fatalf("expected previously cached mark at line 2 to remain in returned snapshot")
	}
}

func TestImplementInterfaceStubs(t *testing.T) {
	ifaceSrc := `package demo

type Closer interface {
	Close() error
}

type ReadWriteCloser interface {
	Closer
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
}
`
	implSrc := `package demo

type Other struct{}

func (o *Other) Write(p []byte) (int, error) { return len(p), nil }

type File struct{}

func (f *File) Read(p []byte) (int, error) { return 0, nil }
`
	eng, ws := newM2TestEngine(t, map[string]string{
		"iface.go": ifaceSrc,
		"impl.go":  implSrc,
	})
	implDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "impl.go"))
	if err != nil {
		t.Fatal(err)
	}
	ifaceLoc := LocationInfo{Path: filepath.Join(ws, "iface.go")}

	// 1. Generates missing methods (Close + Write), skipping already-implemented Read,
	//    and NOT confusing Other.Write with File.Write.
	stubs, err := eng.ImplementInterfaceStubs(context.Background(), implDoc, "File", true, ifaceLoc, "demo.ReadWriteCloser")
	if err != nil {
		t.Fatalf("ImplementInterfaceStubs: %v", err)
	}
	if strings.Contains(stubs, "Read(") {
		t.Fatalf("stubs must skip already-implemented Read method:\n%s", stubs)
	}
	if !strings.Contains(stubs, "func (f *File) Close() error") {
		t.Fatalf("expected Close stub with pointer receiver:\n%s", stubs)
	}
	if !strings.Contains(stubs, "func (f *File) Write(p []byte) (int, error)") {
		t.Fatalf("expected Write stub with pointer receiver:\n%s", stubs)
	}

	// 2. Value receiver option produces `func (f File) ...`.
	valStubs, err := eng.ImplementInterfaceStubs(context.Background(), implDoc, "File", false, ifaceLoc, "ReadWriteCloser")
	if err != nil {
		t.Fatalf("ImplementInterfaceStubs value recv: %v", err)
	}
	if !strings.Contains(valStubs, "func (f File) Close() error") {
		t.Fatalf("expected value receiver stub:\n%s", valStubs)
	}

	// 3. Reads unsaved open buffer edits for the interface file when open in Engine.
	ifaceDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "iface.go"))
	if err != nil {
		t.Fatal(err)
	}
	updatedIface := strings.Replace(ifaceSrc, "Write(p []byte) (int, error)", "Write(p []byte) (int, error)\n\tSync() error", 1)
	ifaceDoc.Buffer.EditRemote(editor.Edit{Start: 0, End: ifaceDoc.Buffer.Len(), Text: updatedIface})
	stubsFromBuf, err := eng.ImplementInterfaceStubs(context.Background(), implDoc, "File", true, ifaceLoc, "ReadWriteCloser")
	if err != nil {
		t.Fatalf("ImplementInterfaceStubs from open buffer: %v", err)
	}
	if !strings.Contains(stubsFromBuf, "func (f *File) Sync() error") {
		t.Fatalf("expected Sync stub read from open interface buffer:\n%s", stubsFromBuf)
	}

	// 4. When all methods are already implemented, returns ("", nil).
	implDoc.Buffer.EditRemote(editor.Edit{
		Start: implDoc.Buffer.Len(),
		End:   implDoc.Buffer.Len(),
		Text:  "\n" + stubsFromBuf,
	})
	emptyStubs, err := eng.ImplementInterfaceStubs(context.Background(), implDoc, "File", true, ifaceLoc, "ReadWriteCloser")
	if err != nil {
		t.Fatalf("ImplementInterfaceStubs when complete: %v", err)
	}
	if emptyStubs != "" {
		t.Fatalf("expected empty stubs when all methods implemented, got:\n%s", emptyStubs)
	}
}

func TestProfileHistoryBenchHistoryCompareAndDebugIdle(t *testing.T) {
	eng, _ := newM2TestEngine(t, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	})

	// 1. ProfileHistory caps at 10 entries (oldest dropped, chronological order).
	if hist := eng.ProfileHistory(); len(hist) != 0 {
		t.Fatalf("initial ProfileHistory len = %d, want 0", len(hist))
	}
	eng.toolsMu.Lock()
	for i := 1; i <= 12; i++ {
		eng.appendProfileHistoryLocked(&gotools.ProfileReport{
			ID:    fmt.Sprintf("prof-%02d", i),
			Label: fmt.Sprintf("run-%d", i),
			Kind:  "cpu",
		})
	}
	eng.toolsMu.Unlock()

	pHist := eng.ProfileHistory()
	if len(pHist) != 10 {
		t.Fatalf("ProfileHistory len = %d, want 10", len(pHist))
	}
	if pHist[0].ID != "prof-03" || pHist[9].ID != "prof-12" {
		t.Fatalf("ProfileHistory bounds = [%s .. %s], want [prof-03 .. prof-12]", pHist[0].ID, pHist[9].ID)
	}
	// Mutating returned slice must not affect engine state.
	pHist[0] = nil
	if eng.ProfileHistory()[0] == nil {
		t.Fatalf("ProfileHistory must return a defensive copy")
	}

	// 2. BenchHistory caps at 10 entries & CompareBenchmarks computes significant deltas.
	if hist := eng.BenchHistory(); len(hist) != 0 {
		t.Fatalf("initial BenchHistory len = %d, want 0", len(hist))
	}
	eng.toolsMu.Lock()
	for i := 1; i <= 12; i++ {
		eng.appendBenchHistoryLocked(&gotools.BenchSnapshot{
			ID:    fmt.Sprintf("bench-%02d", i),
			Label: fmt.Sprintf("snap-%d", i),
		})
	}
	eng.toolsMu.Unlock()

	bHist := eng.BenchHistory()
	if len(bHist) != 10 {
		t.Fatalf("BenchHistory len = %d, want 10", len(bHist))
	}
	if bHist[0].ID != "bench-03" || bHist[9].ID != "bench-12" {
		t.Fatalf("BenchHistory bounds = [%s .. %s], want [bench-03 .. bench-12]", bHist[0].ID, bHist[9].ID)
	}

	baseSnap := &gotools.BenchSnapshot{
		ID:      "base",
		Label:   "baseline",
		Entries: gotools.ParseBenchmarkOutput(strings.Repeat("BenchmarkWork-8   1000   1000 ns/op   256 B/op   4 allocs/op\n", 6)),
	}
	currSnap := &gotools.BenchSnapshot{
		ID:      "curr",
		Label:   "optimized",
		Entries: gotools.ParseBenchmarkOutput(strings.Repeat("BenchmarkWork-8   1000   500 ns/op   128 B/op   2 allocs/op\n", 6)),
	}
	rows := eng.CompareBenchmarks(baseSnap, currSnap)
	if len(rows) != 1 || rows[0].Name != "BenchmarkWork-8" {
		t.Fatalf("unexpected CompareBenchmarks rows: %+v", rows)
	}
	if len(rows[0].Deltas) < 3 || rows[0].Deltas[0].Metric != "ns/op" || rows[0].Deltas[0].Status != "faster" {
		t.Fatalf("expected faster ns/op delta, got %+v", rows[0].Deltas)
	}

	// 3. DebugDumpGoroutines returns a clear error when idle.
	if _, err := eng.DebugDumpGoroutines(context.Background()); err == nil {
		t.Fatalf("expected error from DebugDumpGoroutines when idle")
	}

	// 4. Remote DebugLaunch preserves empty Program (does not default to ".") and formats remote start line.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, launchErr := eng.DebugLaunch(ctx, dap.LaunchConfig{
		Mode:       "remote",
		RemoteAddr: "",
	})
	if launchErr == nil {
		t.Fatalf("expected error from remote DebugLaunch with empty RemoteAddr")
	}
	snap, err := eng.DebugState(context.Background())
	if err != nil {
		t.Fatalf("DebugState: %v", err)
	}
	if snap.Program != "" {
		t.Fatalf("remote DebugLaunch must not default Program to '.', got %q", snap.Program)
	}
	if len(snap.Output) == 0 || !strings.Contains(snap.Output[0], "正在连接远端 Delve") {
		t.Fatalf("expected remote connect start line in snapshot output, got %+v", snap.Output)
	}
}

func TestImplementInterfaceStubs_CrossPackageCrossFileAndMultiFileStruct(t *testing.T) {
	eng, ws := newM2TestEngine(t, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.24\n",
		// Cross-package HTTP-like interface.
		"pkg/httpx/handler.go": `package httpx

type ResponseWriter interface {
	Write([]byte) (int, error)
}

type Request struct {
	Path string
}

type Handler interface {
	ServeHTTP(ResponseWriter, *Request)
}
`,
		// Base package for qualified embedded interface testing.
		"pkg/base/base.go": `package base

type Label string

type Named interface {
	Name() Label
}
`,
		// Cross-file embedded interface inside pkg/store (plus a _test.go file that must be ignored).
		"pkg/store/reader.go": `package store

import "context"

type ID string
type Record struct{ Name string }

type Reader interface {
	Read(ctx context.Context, id ID) (*Record, error)
}
`,
		"pkg/store/store_test.go": `package store

type TestOnlyEmbed interface {
	ShouldNotAppear()
}
`,
		"pkg/store/store.go": `package store

import "example.com/demo/pkg/base"

type Store interface {
	Reader
	base.Named
	Close() error
}
`,
		// Target app package with multi-file struct implementation.
		"pkg/app/server.go": `package app

type Server struct{}
`,
		"pkg/app/impl.go": `package app

type MyStore struct{}

func (m *MyStore) Close() error { return nil }
`,
		"pkg/app/impl_read.go": `package app

import (
	"context"

	"example.com/demo/pkg/store"
)

func (m *MyStore) Read(ctx context.Context, id store.ID) (*store.Record, error) {
	return nil, nil
}
`,
	})

	// 1. Cross-package interface type qualification & needed imports.
	serverDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "pkg", "app", "server.go"))
	if err != nil {
		t.Fatal(err)
	}
	httpxLoc := LocationInfo{Path: filepath.Join(ws, "pkg", "httpx", "handler.go")}
	stubs, neededImports, err := eng.ImplementInterfaceStubsWithImports(
		context.Background(),
		serverDoc,
		"Server",
		true,
		httpxLoc,
		"httpx.Handler",
	)
	if err != nil {
		t.Fatalf("ImplementInterfaceStubsWithImports(httpx.Handler): %v", err)
	}
	if !strings.Contains(stubs, "func (s *Server) ServeHTTP(httpx.ResponseWriter, *httpx.Request)") {
		t.Fatalf("expected cross-package qualified ServeHTTP stub, got:\n%s", stubs)
	}
	if !slices.Equal(neededImports, []string{"example.com/demo/pkg/httpx"}) {
		t.Fatalf("neededImports = %v, want [example.com/demo/pkg/httpx]", neededImports)
	}
	// EnsureImportForGoFile adds the missing package cleanly.
	for _, imp := range neededImports {
		added, impErr := eng.EnsureImportForGoFile(context.Background(), serverDoc, imp)
		if impErr != nil || !added {
			t.Fatalf("EnsureImportForGoFile(%q) = (%v, %v), want (true, nil)", imp, added, impErr)
		}
	}
	if !strings.Contains(serverDoc.Buffer.String(), `"example.com/demo/pkg/httpx"`) {
		t.Fatalf("expected httpx import in server.go:\n%s", serverDoc.Buffer.String())
	}

	// 2. Real stdlib net/http.Handler cross-package qualification (when GOROOT source is available).
	if goroot := runtime.GOROOT(); goroot != "" {
		httpServerPath := filepath.Join(goroot, "src", "net", "http", "server.go")
		if _, statErr := os.Stat(httpServerPath); statErr == nil {
			stdStubs, stdImps, stdErr := eng.ImplementInterfaceStubsWithImports(
				context.Background(),
				serverDoc,
				"Server",
				true,
				LocationInfo{Path: httpServerPath},
				"http.Handler",
			)
			if stdErr != nil {
				t.Fatalf("ImplementInterfaceStubsWithImports(net/http.Handler): %v", stdErr)
			}
			if !strings.Contains(stdStubs, "http.ResponseWriter") || !strings.Contains(stdStubs, "*http.Request") {
				t.Fatalf("expected qualified net/http types in stdlib Handler stub, got:\n%s", stdStubs)
			}
			if !slices.Equal(stdImps, []string{"net/http"}) {
				t.Fatalf("stdlib neededImports = %v, want [net/http]", stdImps)
			}
		}
	}

	// 3. Cross-file embedded interface (`Reader` in reader.go) + qualified embedded interface
	//    (`base.Named` in pkg/base/base.go) + multi-file struct methods (`Close` in impl.go,
	//    `Read` in sibling impl_read.go): only `Name` is missing!
	implDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "pkg", "app", "impl.go"))
	if err != nil {
		t.Fatal(err)
	}
	storeLoc := LocationInfo{Path: filepath.Join(ws, "pkg", "store", "store.go")}
	storeStubs, storeImps, err := eng.ImplementInterfaceStubsWithImports(
		context.Background(),
		implDoc,
		"MyStore",
		true,
		storeLoc,
		"store.Store",
	)
	if err != nil {
		t.Fatalf("ImplementInterfaceStubsWithImports(store.Store): %v", err)
	}
	if strings.Contains(storeStubs, "Close(") || strings.Contains(storeStubs, "Read(") {
		t.Fatalf("already-implemented methods across sibling files must not be duplicated:\n%s", storeStubs)
	}
	if !strings.Contains(storeStubs, "func (m *MyStore) Name() base.Label") {
		t.Fatalf("expected qualified embedded Name() base.Label stub, got:\n%s", storeStubs)
	}
	if !slices.Equal(storeImps, []string{"example.com/demo/pkg/base"}) {
		t.Fatalf("storeImps = %v, want [example.com/demo/pkg/base] (Read was already implemented)", storeImps)
	}

	// 4. Unsaved open buffer edit in sibling file `impl_read.go` implementing `Name()` is respected,
	//    and a brand-new struct with no methods gets ALL 3 methods (Read from reader.go, Name from
	//    base.Named, Close from store.go) with qualified types & needed imports!
	allStubs, allImps, err := eng.ImplementInterfaceStubsWithImports(
		context.Background(),
		serverDoc,
		"Server",
		true,
		storeLoc,
		"store.Store",
	)
	if err != nil {
		t.Fatalf("ImplementInterfaceStubsWithImports(Server -> store.Store): %v", err)
	}
	for _, want := range []string{
		"func (s *Server) Read(ctx context.Context, id store.ID) (*store.Record, error)",
		"func (s *Server) Name() base.Label",
		"func (s *Server) Close() error",
	} {
		if !strings.Contains(allStubs, want) {
			t.Fatalf("missing %q in stubs:\n%s", want, allStubs)
		}
	}
	wantAllImps := []string{"context", "example.com/demo/pkg/base", "example.com/demo/pkg/store"}
	if !slices.Equal(allImps, wantAllImps) {
		t.Fatalf("allImps = %v, want %v", allImps, wantAllImps)
	}

	// Add `Name()` only in memory (unsaved) to sibling open buffer `impl_read.go`.
	implReadDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "pkg", "app", "impl_read.go"))
	if err != nil {
		t.Fatal(err)
	}
	implReadDoc.Buffer.EditRemote(editor.Edit{
		Start: implReadDoc.Buffer.Len(),
		End:   implReadDoc.Buffer.Len(),
		Text:  "\nfunc (m *MyStore) Name() string { return \"\" }\n",
	})
	noneLeft, noneImps, err := eng.ImplementInterfaceStubsWithImports(
		context.Background(),
		implDoc,
		"MyStore",
		true,
		storeLoc,
		"store.Store",
	)
	if err != nil {
		t.Fatalf("ImplementInterfaceStubsWithImports after unsaved sibling edit: %v", err)
	}
	if noneLeft != "" || len(noneImps) != 0 {
		t.Fatalf("expected no remaining stubs after unsaved sibling implementation, got stubs=%q imps=%v", noneLeft, noneImps)
	}
}

func TestEnsureImportForGoFile_BlocksExternalReadOnly(t *testing.T) {
	eng, _ := newM2TestEngine(t, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	})

	// Create an external Go file outside the workspace root (simulating GOROOT / GOMODCACHE).
	extDir := t.TempDir()
	extPath := filepath.Join(extDir, "ext.go")
	origSrc := "package ext\n\nfunc Hello() {}\n"
	if err := os.WriteFile(extPath, []byte(origSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	extDoc, err := eng.GetOrOpenDocument(extPath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument(external): %v", err)
	}
	if !extDoc.ExternalReadOnly {
		t.Fatalf("expected external document to be flagged ExternalReadOnly=true")
	}

	verBefore := extDoc.Buffer.Version()
	added, err := eng.EnsureImportForGoFile(context.Background(), extDoc, "fmt")
	if !errors.Is(err, ErrReadOnlyExternal) {
		t.Fatalf("EnsureImportForGoFile(ExternalReadOnly) err = %v, want ErrReadOnlyExternal", err)
	}
	if added {
		t.Fatalf("EnsureImportForGoFile(ExternalReadOnly) added = true, want false")
	}
	if extDoc.Buffer.Version() != verBefore {
		t.Fatalf("ExternalReadOnly buffer version changed: %d -> %d", verBefore, extDoc.Buffer.Version())
	}
	if extDoc.Buffer.String() != origSrc {
		t.Fatalf("ExternalReadOnly buffer mutated:\n%s", extDoc.Buffer.String())
	}
	diskAfter, err := os.ReadFile(extPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(diskAfter) != origSrc {
		t.Fatalf("ExternalReadOnly disk file mutated:\n%s", string(diskAfter))
	}
}
