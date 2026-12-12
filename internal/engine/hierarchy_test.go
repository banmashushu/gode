package engine

import (
	"bufio"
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

// TestHelperHierarchyFakeLSPServer is a deterministic in-process-spawnable JSON-RPC 2.0
// LSP server for testing M1 hierarchy, selectionRange, documentHighlight, codeLens,
// modernize codeAction, and server-initiated window requests without external binaries.
func TestHelperHierarchyFakeLSPServer(t *testing.T) {
	if os.Getenv("GODE_HIERARCHY_FAKE_LSP") == "" {
		return
	}
	logPath := os.Getenv("GODE_HIERARCHY_LSP_LOG")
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

	reader := bufio.NewReader(os.Stdin)
	var writeMu sync.Mutex
	writeMsg := func(msg map[string]any) {
		payload, _ := json.Marshal(msg)
		writeMu.Lock()
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(payload), payload)
		writeMu.Unlock()
	}
	writeResp := func(id json.RawMessage, result any) {
		rawRes, _ := json.Marshal(result)
		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  json.RawMessage(rawRes),
		})
	}

	// Track server->client request responses for synchronous verification.
	var (
		srvReqID int64 = 1000
		srvMu    sync.Mutex
		srvWait  = make(map[int64]chan json.RawMessage)
	)
	callClient := func(method string, params any) json.RawMessage {
		srvMu.Lock()
		srvReqID++
		id := srvReqID
		ch := make(chan json.RawMessage, 1)
		srvWait[id] = ch
		srvMu.Unlock()
		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		return <-ch
	}

	makeCallItem := func(uri, name string, line int) lsp.CallHierarchyItem {
		rng := lsp.Range{
			Start: lsp.Position{Line: line, Character: 0},
			End:   lsp.Position{Line: line, Character: len(name)},
		}
		return lsp.CallHierarchyItem{
			Name:           name,
			Kind:           12, // Function
			Detail:         "pkg",
			URI:            uri,
			Range:          rng,
			SelectionRange: rng,
		}
	}
	makeTypeItem := func(uri, name string, kind, line int) lsp.TypeHierarchyItem {
		rng := lsp.Range{
			Start: lsp.Position{Line: line, Character: 0},
			End:   lsp.Position{Line: line, Character: len(name)},
		}
		return lsp.TypeHierarchyItem{
			Name:           name,
			Kind:           kind,
			Detail:         "pkg",
			URI:            uri,
			Range:          rng,
			SelectionRange: rng,
		}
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
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		// Response from client to a server-initiated request.
		if msg.Method == "" && len(msg.ID) > 0 {
			var id int64
			if json.Unmarshal(msg.ID, &id) == nil {
				srvMu.Lock()
				ch := srvWait[id]
				delete(srvWait, id)
				srvMu.Unlock()
				if ch != nil {
					ch <- msg.Result
				}
			}
			continue
		}

		switch msg.Method {
		case "initialize":
			writeResp(msg.ID, map[string]any{
				"capabilities": map[string]any{
					"callHierarchyProvider":     true,
					"typeHierarchyProvider":     true,
					"selectionRangeProvider":    true,
					"documentHighlightProvider": true,
					"codeLensProvider":          map[string]any{"resolveProvider": true},
					"codeActionProvider":        true,
				},
			})

		case "textDocument/prepareCallHierarchy":
			var p lsp.TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			name := "funcA"
			if p.Position.Line == 5 {
				name = "selfRec"
			}
			writeResp(msg.ID, []lsp.CallHierarchyItem{makeCallItem(p.TextDocument.URI, name, p.Position.Line)})

		case "callHierarchy/incomingCalls":
			var p struct {
				Item lsp.CallHierarchyItem `json:"item"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			switch p.Item.Name {
			case "funcA":
				writeResp(msg.ID, []lsp.CallHierarchyIncomingCall{
					{
						From: makeCallItem(p.Item.URI, "funcB", 10),
						FromRanges: []lsp.Range{{
							Start: lsp.Position{Line: 11, Character: 4},
							End:   lsp.Position{Line: 11, Character: 9},
						}},
					},
				})
			case "funcB":
				// Mutual cycle back to funcA + non-cyclic caller funcMain.
				writeResp(msg.ID, []lsp.CallHierarchyIncomingCall{
					{
						From: makeCallItem(p.Item.URI, "funcA", 2),
						FromRanges: []lsp.Range{{
							Start: lsp.Position{Line: 3, Character: 4},
							End:   lsp.Position{Line: 3, Character: 9},
						}},
					},
					{
						From: makeCallItem(p.Item.URI, "funcMain", 20),
						FromRanges: []lsp.Range{{
							Start: lsp.Position{Line: 21, Character: 4},
							End:   lsp.Position{Line: 21, Character: 9},
						}},
					},
				})
			case "selfRec":
				writeResp(msg.ID, []lsp.CallHierarchyIncomingCall{
					{
						From: makeCallItem(p.Item.URI, "selfRec", 5),
						FromRanges: []lsp.Range{{
							Start: lsp.Position{Line: 6, Character: 4},
							End:   lsp.Position{Line: 6, Character: 11},
						}},
					},
				})
			default:
				writeResp(msg.ID, []lsp.CallHierarchyIncomingCall{})
			}

		case "callHierarchy/outgoingCalls":
			var p struct {
				Item lsp.CallHierarchyItem `json:"item"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			switch p.Item.Name {
			case "funcA":
				writeResp(msg.ID, []lsp.CallHierarchyOutgoingCall{
					{
						To: makeCallItem(p.Item.URI, "funcB", 10),
						FromRanges: []lsp.Range{{
							Start: lsp.Position{Line: 3, Character: 4},
							End:   lsp.Position{Line: 3, Character: 9},
						}},
					},
				})
			case "funcB":
				writeResp(msg.ID, []lsp.CallHierarchyOutgoingCall{
					{
						To: makeCallItem(p.Item.URI, "funcA", 2),
						FromRanges: []lsp.Range{{
							Start: lsp.Position{Line: 11, Character: 4},
							End:   lsp.Position{Line: 11, Character: 9},
						}},
					},
				})
			default:
				writeResp(msg.ID, []lsp.CallHierarchyOutgoingCall{})
			}

		case "textDocument/prepareTypeHierarchy":
			var p lsp.TextDocumentPositionParams
			_ = json.Unmarshal(msg.Params, &p)
			writeResp(msg.ID, []lsp.TypeHierarchyItem{makeTypeItem(p.TextDocument.URI, "Reader", 11, 2)})

		case "typeHierarchy/subtypes":
			var p struct {
				Item lsp.TypeHierarchyItem `json:"item"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			switch p.Item.Name {
			case "Reader":
				writeResp(msg.ID, []lsp.TypeHierarchyItem{makeTypeItem(p.Item.URI, "BufReader", 23, 8)})
			case "BufReader":
				// Cycle back to Reader to verify type hierarchy cycle guard.
				writeResp(msg.ID, []lsp.TypeHierarchyItem{makeTypeItem(p.Item.URI, "Reader", 11, 2)})
			default:
				writeResp(msg.ID, []lsp.TypeHierarchyItem{})
			}

		case "typeHierarchy/supertypes":
			var p struct {
				Item lsp.TypeHierarchyItem `json:"item"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if p.Item.Name == "Reader" {
				writeResp(msg.ID, []lsp.TypeHierarchyItem{makeTypeItem(p.Item.URI, "Closer", 11, 1)})
			} else {
				writeResp(msg.ID, []lsp.TypeHierarchyItem{})
			}

		case "textDocument/selectionRange":
			// Nested chain with duplicate intermediate span and UTF-16 positions on line 1 ("msg := \"你好😀\" // end").
			sr := lsp.SelectionRange{
				Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 8}, End: lsp.Position{Line: 1, Character: 12}}, // 你好😀 (2 BMP + 2 UTF-16 surrogate units = 4)
				Parent: &lsp.SelectionRange{
					// Duplicate range to verify deduplication.
					Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 8}, End: lsp.Position{Line: 1, Character: 12}},
					Parent: &lsp.SelectionRange{
						Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 7}, End: lsp.Position{Line: 1, Character: 13}}, // "你好😀"
						Parent: &lsp.SelectionRange{
							Range: lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 3, Character: 0}}, // whole doc
						},
					},
				},
			}
			writeResp(msg.ID, []lsp.SelectionRange{sr})

		case "textDocument/documentHighlight":
			writeResp(msg.ID, []lsp.DocumentHighlight{
				{
					Range: lsp.Range{Start: lsp.Position{Line: 2, Character: 1}, End: lsp.Position{Line: 2, Character: 4}},
					Kind:  lsp.HighlightRead,
				},
				{
					Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 1}, End: lsp.Position{Line: 1, Character: 4}},
					Kind:  lsp.HighlightWrite,
				},
				{
					Range: lsp.Range{Start: lsp.Position{Line: 3, Character: 1}, End: lsp.Position{Line: 3, Character: 4}},
					Kind:  0, // defaults to HighlightText (1)
				},
			})

		case "textDocument/codeLens":
			var p struct {
				TextDocument lsp.TextDocumentIdentifier `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logLine("codeLens:" + filepath.Base(lsp.URIToPath(p.TextDocument.URI)))
			writeResp(msg.ID, []lsp.CodeLens{
				{
					Range: lsp.Range{Start: lsp.Position{Line: 4, Character: 0}, End: lsp.Position{Line: 4, Character: 10}},
					Data:  json.RawMessage(`{"unresolved":true}`),
				},
				{
					Range: lsp.Range{Start: lsp.Position{Line: 1, Character: 0}, End: lsp.Position{Line: 1, Character: 10}},
					Command: &lsp.Command{
						Title:     "run go generate",
						Command:   "gopls.generate",
						Arguments: []any{"./..."},
					},
				},
			})

		case "codeLens/resolve":
			var lens lsp.CodeLens
			_ = json.Unmarshal(msg.Params, &lens)
			logLine("codeLens/resolve")
			lens.Command = &lsp.Command{
				Title:     "tidy go.mod",
				Command:   "gopls.tidy",
				Arguments: []any{"go.mod"},
			}
			writeResp(msg.ID, lens)

		case "workspace/executeCommand":
			var p struct {
				Command   string `json:"command"`
				Arguments []any  `json:"arguments"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logLine("executeCommand:" + p.Command)
			switch p.Command {
			case "test.triggerShowMessageRequest":
				// Run in goroutine so readLoop keeps reading the client's reply!
				go func(reqID json.RawMessage) {
					res := callClient("window/showMessageRequest", lsp.ShowMessageRequestParams{
						Type:    2,
						Message: "Reload workspace?",
						Actions: []lsp.MessageActionItem{{Title: "Yes"}, {Title: "No"}},
					})
					logLine("showMessageRequestResult:" + strings.TrimSpace(string(res)))
					writeResp(reqID, nil)
				}(msg.ID)
			case "test.triggerShowDocument":
				go func(reqID json.RawMessage) {
					res := callClient("window/showDocument", lsp.ShowDocumentParams{
						URI:      "https://example.com/docs",
						External: true,
					})
					logLine("showDocumentResult:" + strings.TrimSpace(string(res)))
					writeResp(reqID, nil)
				}(msg.ID)
			default:
				writeResp(msg.ID, nil)
			}

		case "textDocument/codeAction":
			var p struct {
				TextDocument lsp.TextDocumentIdentifier `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			writeResp(msg.ID, []lsp.CodeAction{
				{
					Title: "Extract function",
					Kind:  "refactor.extract",
					Edit: &lsp.WorkspaceEdit{
						Changes: map[string][]lsp.TextEdit{
							p.TextDocument.URI: {{
								Range:   lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 0, Character: 0}},
								NewText: "// SHOULD_NOT_BE_APPLIED\n",
							}},
						},
					},
				},
				{
					Title:       "Modernize interface{} to any",
					Kind:        "source.fixAll",
					IsPreferred: true,
					Edit: &lsp.WorkspaceEdit{
						Changes: map[string][]lsp.TextEdit{
							p.TextDocument.URI: {{
								Range:   lsp.Range{Start: lsp.Position{Line: 2, Character: 6}, End: lsp.Position{Line: 2, Character: 17}},
								NewText: "any",
							}},
						},
					},
				},
			})

		case "exit":
			os.Exit(0)

		default:
			if len(msg.ID) > 0 {
				writeResp(msg.ID, nil)
			}
		}
	}
}

func startHierarchyFakeEngine(t *testing.T, files map[string]string) (*Engine, string, string) {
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
	logPath := filepath.Join(ws, "fake-lsp.log")
	t.Setenv("GODE_HIERARCHY_FAKE_LSP", "1")
	t.Setenv("GODE_HIERARCHY_LSP_LOG", logPath)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	cfg := lsp.ServerConfig{
		Name:        "fake-gopls",
		Command:     exe,
		Args:        []string{"-test.run=^TestHelperHierarchyFakeLSPServer$"},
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

func TestCallHierarchyCycleDetectionAndDepth(t *testing.T) {
	eng, ws, _ := startHierarchyFakeEngine(t, map[string]string{
		"main.go": "package main\n\nfunc funcA() {\n\tfuncB()\n}\nfunc selfRec() {\n\tselfRec()\n}\n\n\nfunc funcB() {\n\tfuncA()\n}\n\n\n\n\n\n\n\nfunc funcMain() {\n\tfuncB()\n}\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mainFile := filepath.Join(ws, "main.go")

	// 1. Mutual cycle A <- B <- A (plus sibling funcMain) with maxDepth=5 must terminate and mark cyclic node!
	roots, err := eng.CallHierarchy(ctx, mainFile, 3, 1, "incoming", 5)
	if err != nil {
		t.Fatalf("CallHierarchy incoming: %v", err)
	}
	if len(roots) != 1 || roots[0].Name != "funcA" {
		t.Fatalf("unexpected roots: %+v", roots)
	}
	if len(roots[0].Children) != 1 || roots[0].Children[0].Name != "funcB" {
		t.Fatalf("expected funcB caller of funcA, got %+v", roots[0].Children)
	}
	funcB := roots[0].Children[0]
	if len(funcB.CallSites) != 1 || funcB.CallSites[0].Line != 12 {
		t.Fatalf("expected call site at line 12, got %+v", funcB.CallSites)
	}
	if len(funcB.Children) != 2 {
		t.Fatalf("expected 2 callers of funcB (cyclic funcA + funcMain), got %+v", funcB.Children)
	}
	cyclicA := funcB.Children[0]
	if cyclicA.Name != "funcA" || !cyclicA.Cyclic {
		t.Fatalf("expected funcA child to be marked Cyclic=true, got %+v", cyclicA)
	}
	if len(cyclicA.Children) != 0 {
		t.Fatalf("cyclic node must not be expanded further, got %+v", cyclicA.Children)
	}
	if funcB.Children[1].Name != "funcMain" || funcB.Children[1].Cyclic {
		t.Fatalf("expected non-cyclic funcMain sibling, got %+v", funcB.Children[1])
	}

	// 2. Direct self-recursion selfRec <- selfRec must mark Cyclic=true and stop!
	selfRoots, err := eng.CallHierarchy(ctx, mainFile, 6, 1, "incoming", 4)
	if err != nil {
		t.Fatalf("CallHierarchy selfRec: %v", err)
	}
	if len(selfRoots) != 1 || len(selfRoots[0].Children) != 1 {
		t.Fatalf("unexpected selfRec tree: %+v", selfRoots)
	}
	if !selfRoots[0].Children[0].Cyclic || len(selfRoots[0].Children[0].Children) != 0 {
		t.Fatalf("expected direct self-recursion to be marked Cyclic=true and unexpanded, got %+v", selfRoots[0].Children[0])
	}

	// 3. Outgoing calls + lazy ExpandCallHierarchyNode with explicit ancestors map.
	doc, err := eng.GetOrOpenDocument(mainFile)
	if err != nil {
		t.Fatal(err)
	}
	prep, err := eng.PrepareCallHierarchyAtOffset(ctx, doc, lspPosToOffset(doc.Buffer, lsp.Position{Line: 2, Character: 0}))
	if err != nil || len(prep) != 1 {
		t.Fatalf("PrepareCallHierarchyAtOffset: %+v, err=%v", prep, err)
	}
	outChildren, err := eng.ExpandCallHierarchyNode(ctx, prep[0], "outgoing", map[string]bool{prep[0].Key: true})
	if err != nil || len(outChildren) != 1 || outChildren[0].Name != "funcB" {
		t.Fatalf("ExpandCallHierarchyNode outgoing: %+v, err=%v", outChildren, err)
	}
	// Expanding funcB outgoing with funcA in ancestors must mark funcA cyclic.
	grandChildren, err := eng.ExpandCallHierarchyNode(ctx, outChildren[0], "outgoing", map[string]bool{prep[0].Key: true, outChildren[0].Key: true})
	if err != nil || len(grandChildren) != 1 || !grandChildren[0].Cyclic {
		t.Fatalf("expected cyclic funcA on lazy expand, got %+v, err=%v", grandChildren, err)
	}
	// Outgoing call site should point into caller funcA's line 4 (0-based 3).
	if len(outChildren[0].CallSites) != 1 || outChildren[0].CallSites[0].Line != 4 {
		t.Fatalf("expected outgoing call site line 4, got %+v", outChildren[0].CallSites)
	}

	// 4. Invalid direction returns error.
	if _, err := eng.CallHierarchy(ctx, mainFile, 3, 1, "sideways", 2); err == nil {
		t.Fatalf("expected error for invalid direction")
	}
}

func TestTypeHierarchyCycleDetectionAndSupertypes(t *testing.T) {
	eng, ws, _ := startHierarchyFakeEngine(t, map[string]string{
		"types.go": "package main\n\ntype Reader interface{}\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	file := filepath.Join(ws, "types.go")

	// Subtypes with cycle Reader -> BufReader -> Reader.
	roots, err := eng.TypeHierarchy(ctx, file, 3, 1, "subtypes", 4)
	if err != nil {
		t.Fatalf("TypeHierarchy subtypes: %v", err)
	}
	if len(roots) != 1 || roots[0].Name != "Reader" {
		t.Fatalf("unexpected type roots: %+v", roots)
	}
	if len(roots[0].Children) != 1 || roots[0].Children[0].Name != "BufReader" {
		t.Fatalf("expected BufReader subtype, got %+v", roots[0].Children)
	}
	if len(roots[0].Children[0].Children) != 1 || !roots[0].Children[0].Children[0].Cyclic {
		t.Fatalf("expected cyclic Reader back-edge, got %+v", roots[0].Children[0].Children)
	}

	// Supertypes via PrepareTypeHierarchyAtOffset + ExpandTypeHierarchyNode.
	doc, err := eng.GetOrOpenDocument(file)
	if err != nil {
		t.Fatal(err)
	}
	prep, err := eng.PrepareTypeHierarchyAtOffset(ctx, doc, 14)
	if err != nil || len(prep) != 1 {
		t.Fatalf("PrepareTypeHierarchyAtOffset: %+v, err=%v", prep, err)
	}
	supers, err := eng.ExpandTypeHierarchyNode(ctx, prep[0], "supertypes", nil)
	if err != nil || len(supers) != 1 || supers[0].Name != "Closer" {
		t.Fatalf("ExpandTypeHierarchyNode supertypes: %+v, err=%v", supers, err)
	}
}

func TestSelectionRangesFlatteningAndUTF16Mapping(t *testing.T) {
	// Line 0: "package main"
	// Line 1: "msg := \"你好😀\" // end"
	// Line 2: "var _ = msg"
	src := "package main\nmsg := \"你好😀\" // end\nvar _ = msg\n"
	eng, ws, _ := startHierarchyFakeEngine(t, map[string]string{
		"sel.go": src,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	doc, err := eng.GetOrOpenDocument(filepath.Join(ws, "sel.go"))
	if err != nil {
		t.Fatal(err)
	}
	spans, err := eng.SelectionRangesAtOffset(ctx, doc, 22)
	if err != nil {
		t.Fatalf("SelectionRangesAtOffset: %v", err)
	}
	// Duplicate range must be deduplicated: 4 nested ranges -> 3 unique spans!
	if len(spans) != 3 {
		t.Fatalf("len(spans) = %d, want 3 (deduplicated); got %+v", len(spans), spans)
	}
	// Span 0: innermost "你好😀" (UTF-16 col 8..12 -> 3+3+4 = 10 UTF-8 bytes)
	got0 := src[spans[0].StartOffset:spans[0].EndOffset]
	if got0 != "你好😀" {
		t.Fatalf("span[0] text = %q, want %q (span=%+v)", got0, "你好😀", spans[0])
	}
	// Span 1: quoted "\"你好😀\""
	got1 := src[spans[1].StartOffset:spans[1].EndOffset]
	if got1 != "\"你好😀\"" {
		t.Fatalf("span[1] text = %q, want %q", got1, "\"你好😀\"")
	}
	// Span 2: whole file
	if spans[2].StartOffset != 0 || spans[2].EndOffset != len(src) {
		t.Fatalf("span[2] = [%d,%d), want [0,%d)", spans[2].StartOffset, spans[2].EndOffset, len(src))
	}
}

func TestDocumentHighlightsOrderingAndKinds(t *testing.T) {
	src := "package main\n\tfoo := 1\n\tbar := foo\n\t_ = foo\n"
	eng, ws, _ := startHierarchyFakeEngine(t, map[string]string{
		"hl.go": src,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	doc, err := eng.GetOrOpenDocument(filepath.Join(ws, "hl.go"))
	if err != nil {
		t.Fatal(err)
	}
	spans, err := eng.DocumentHighlightsAtOffset(ctx, doc, 15)
	if err != nil {
		t.Fatalf("DocumentHighlightsAtOffset: %v", err)
	}
	if len(spans) != 3 {
		t.Fatalf("len(spans) = %d, want 3", len(spans))
	}
	// Must be sorted by StartOffset: line 2 (write=3), line 3 (read=2), line 4 (default text=1).
	if spans[0].Line != 2 || spans[0].Kind != lsp.HighlightWrite || src[spans[0].StartOffset:spans[0].EndOffset] != "foo" {
		t.Fatalf("unexpected spans[0]: %+v", spans[0])
	}
	if spans[1].Line != 3 || spans[1].Kind != lsp.HighlightRead {
		t.Fatalf("unexpected spans[1]: %+v", spans[1])
	}
	if spans[2].Line != 4 || spans[2].Kind != lsp.HighlightText {
		t.Fatalf("unexpected spans[2]: %+v", spans[2])
	}
}

func TestCodeLensesFilteringAndExecution(t *testing.T) {
	eng, ws, logPath := startHierarchyFakeEngine(t, map[string]string{
		"plain.go": "package main\n\nfunc main() {}\n",
		"gen.go":   "package main\n\n//go:generate echo hello\nfunc gen() {}\n",
		"go.mod":   "module example.com/test\n\ngo 1.24\n",
		"go.work":  "go 1.24\n\nuse .\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Ordinary .go file without //go:generate must NOT trigger textDocument/codeLens!
	plainDoc, err := eng.GetOrOpenDocument(filepath.Join(ws, "plain.go"))
	if err != nil {
		t.Fatal(err)
	}
	lenses, err := eng.CodeLensesForDoc(ctx, plainDoc)
	if err != nil || len(lenses) != 0 {
		t.Fatalf("expected no lenses for plain.go, got %+v, err=%v", lenses, err)
	}
	if data, _ := os.ReadFile(logPath); strings.Contains(string(data), "codeLens:plain.go") {
		t.Fatalf("CodeLensesForDoc must skip LSP request for ordinary .go files, log=%s", string(data))
	}

	// 2. go.mod, go.work, and //go:generate files DO query textDocument/codeLens!
	for _, rel := range []string{"go.mod", "go.work", "gen.go"} {
		doc, err := eng.GetOrOpenDocument(filepath.Join(ws, rel))
		if err != nil {
			t.Fatal(err)
		}
		got, err := eng.CodeLensesForDoc(ctx, doc)
		if err != nil {
			t.Fatalf("CodeLensesForDoc(%s): %v", rel, err)
		}
		if len(got) != 2 {
			t.Fatalf("CodeLensesForDoc(%s) len = %d, want 2", rel, len(got))
		}
		// Sorted by Line: line 2 (resolved) then line 5 (unresolved).
		if got[0].Line != 2 || got[0].Command != "gopls.generate" || got[0].Title != "run go generate" {
			t.Fatalf("unexpected first lens for %s: %+v", rel, got[0])
		}
		if got[1].Line != 5 || got[1].Command != "" {
			t.Fatalf("unexpected unresolved second lens for %s: %+v", rel, got[1])
		}

		if rel == "go.mod" {
			// Execute resolved lens directly (no resolve call).
			if err := eng.ExecuteCodeLens(ctx, doc, got[0]); err != nil {
				t.Fatalf("ExecuteCodeLens resolved: %v", err)
			}
			// Execute unresolved lens (triggers codeLens/resolve then workspace/executeCommand).
			if err := eng.ExecuteCodeLens(ctx, doc, got[1]); err != nil {
				t.Fatalf("ExecuteCodeLens unresolved: %v", err)
			}
		}
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	for _, want := range []string{
		"codeLens:go.mod",
		"codeLens:go.work",
		"codeLens:gen.go",
		"executeCommand:gopls.generate",
		"codeLens/resolve",
		"executeCommand:gopls.tidy",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected %q in fake LSP log:\n%s", want, logText)
		}
	}
}

func TestApplyModernizeFixes(t *testing.T) {
	eng, ws, _ := startHierarchyFakeEngine(t, map[string]string{
		"mod.go": "package main\n\nvar x interface{}\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	doc, err := eng.GetOrOpenDocument(filepath.Join(ws, "mod.go"))
	if err != nil {
		t.Fatal(err)
	}
	touched, err := eng.ApplyModernizeFixes(ctx, doc)
	if err != nil {
		t.Fatalf("ApplyModernizeFixes: %v", err)
	}
	if len(touched) != 1 || touched[0] != "mod.go" {
		t.Fatalf("touched = %v, want [mod.go]", touched)
	}
	got := doc.Buffer.String()
	if strings.Contains(got, "SHOULD_NOT_BE_APPLIED") {
		t.Fatalf("unrelated refactor action was erroneously applied:\n%s", got)
	}
	if !strings.Contains(got, "var x any") {
		t.Fatalf("expected modernize fix to replace interface{} with any, got:\n%s", got)
	}
}

func TestLSPServerRequestHandlersLiveAndNewClients(t *testing.T) {
	eng, ws, logPath := startHierarchyFakeEngine(t, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Register handlers AFTER StartLSP -> must update the already-running LSP client!
	var gotMsgTitle string
	var gotMsgActions []string
	eng.SetLSPMessageRequestHandler(func(title string, msgType int, actions []string) (string, bool) {
		gotMsgTitle = title
		gotMsgActions = append([]string(nil), actions...)
		return "Yes", true
	})

	var gotDocURI string
	var gotDocExternal bool
	eng.SetLSPShowDocumentHandler(func(uri string, external bool, sel *lsp.Range) bool {
		gotDocURI = uri
		gotDocExternal = external
		return true
	})

	client := eng.getLSPForLang("go")
	if client == nil {
		t.Fatalf("expected running go LSP client")
	}
	if err := client.ExecuteCommand(ctx, lsp.Command{Command: "test.triggerShowMessageRequest"}); err != nil {
		t.Fatalf("triggerShowMessageRequest: %v", err)
	}
	if err := client.ExecuteCommand(ctx, lsp.Command{Command: "test.triggerShowDocument"}); err != nil {
		t.Fatalf("triggerShowDocument: %v", err)
	}

	if gotMsgTitle != "Reload workspace?" || len(gotMsgActions) != 2 || gotMsgActions[0] != "Yes" {
		t.Fatalf("unexpected message request callback args: title=%q actions=%v", gotMsgTitle, gotMsgActions)
	}
	if gotDocURI != "https://example.com/docs" || !gotDocExternal {
		t.Fatalf("unexpected showDocument callback args: uri=%q external=%v", gotDocURI, gotDocExternal)
	}

	rawLog, _ := os.ReadFile(logPath)
	logText := string(rawLog)
	if !strings.Contains(logText, `showMessageRequestResult:{"title":"Yes"}`) {
		t.Fatalf("expected showMessageRequest reply in log:\n%s", logText)
	}
	if !strings.Contains(logText, `showDocumentResult:{"success":true}`) {
		t.Fatalf("expected showDocument reply in log:\n%s", logText)
	}

	// Restart LSP -> newly started client must inherit already-registered handlers automatically!
	gotMsgTitle = ""
	gotDocURI = ""
	if err := eng.StartLSPByKey(ctx, "go"); err != nil {
		t.Fatalf("StartLSPByKey: %v", err)
	}
	client2 := eng.getLSPForLang("go")
	if client2 == nil || client2 == client {
		t.Fatalf("expected fresh LSP client after restart")
	}
	if err := client2.ExecuteCommand(ctx, lsp.Command{Command: "test.triggerShowMessageRequest"}); err != nil {
		t.Fatalf("triggerShowMessageRequest on restarted client: %v", err)
	}
	if err := client2.ExecuteCommand(ctx, lsp.Command{Command: "test.triggerShowDocument"}); err != nil {
		t.Fatalf("triggerShowDocument on restarted client: %v", err)
	}
	if gotMsgTitle != "Reload workspace?" || gotDocURI != "https://example.com/docs" {
		t.Fatalf("restarted LSP client did not inherit registered handlers: msg=%q doc=%q", gotMsgTitle, gotDocURI)
	}
	_ = ws
}
