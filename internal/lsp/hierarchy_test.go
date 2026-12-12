package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// pipeHarness wires a Client to an in-memory bidirectional LSP JSON-RPC pipe pair.
type pipeHarness struct {
	client    *Client
	srvRead   *bufio.Reader
	srvWrite  io.WriteCloser
	cliWrite  io.WriteCloser
	cliRead   io.ReadCloser
	srvSendMu sync.Mutex
}

func newPipeHarness(t *testing.T, onDiag func(uri string, diags []Diagnostic)) *pipeHarness {
	t.Helper()
	srvR, cliW := io.Pipe()
	cliR, srvW := io.Pipe()

	c := &Client{
		cfg:           GoplsConfig(),
		rootDir:       t.TempDir(),
		stdin:         cliW,
		stdout:        bufio.NewReader(cliR),
		stderr:        boundedBuffer{max: maxStderrBytes},
		pending:       make(map[int64]chan pendingResponse),
		progressItems: make(map[string]progressEntry),
		onDiagnostics: onDiag,
		done:          make(chan struct{}),
	}
	go c.readLoop()

	h := &pipeHarness{
		client:   c,
		srvRead:  bufio.NewReader(srvR),
		srvWrite: srvW,
		cliWrite: cliW,
		cliRead:  cliR,
	}
	t.Cleanup(func() {
		c.closed.Store(true)
		_ = cliW.Close()
		_ = srvW.Close()
		_ = srvR.Close()
		_ = cliR.Close()
		select {
		case <-c.done:
		case <-time.After(time.Second):
		}
	})
	return h
}

func (h *pipeHarness) readFromClient() (rpcMessage, []byte, error) {
	contentLen := -1
	for {
		line, err := h.srvRead.ReadString('\n')
		if err != nil {
			return rpcMessage{}, nil, err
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
		return rpcMessage{}, nil, fmt.Errorf("invalid content-length: %d", contentLen)
	}
	body := make([]byte, contentLen)
	if _, err := io.ReadFull(h.srvRead, body); err != nil {
		return rpcMessage{}, nil, err
	}
	var msg rpcMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return rpcMessage{}, body, err
	}
	return msg, body, nil
}

func (h *pipeHarness) sendToClient(msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	h.srvSendMu.Lock()
	defer h.srvSendMu.Unlock()
	if _, err := io.WriteString(h.srvWrite, header); err != nil {
		return err
	}
	_, err = h.srvWrite.Write(body)
	return err
}

func (h *pipeHarness) replyResult(id *json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  raw,
	})
}

func TestBuildGoplsSettingsM1Options(t *testing.T) {
	// Default full workspace config.
	cfg := GoplsConfig()
	opts := BuildGoplsSettings(cfg, nil)

	lenses, ok := opts["codelenses"].(map[string]any)
	if !ok {
		t.Fatalf("expected codelenses map, got %#v", opts["codelenses"])
	}
	wantLenses := map[string]bool{
		"tidy":               true,
		"upgrade_dependency": true,
		"run_govulncheck":    true,
		"generate":           true,
		"regenerate_cgo":     false,
		"test":               false,
		"vendor":             false,
	}
	for k, want := range wantLenses {
		if lenses[k] != want {
			t.Fatalf("codelenses[%q] = %#v, want %v", k, lenses[k], want)
		}
	}

	hints, ok := opts["hints"].(map[string]any)
	if !ok {
		t.Fatalf("expected hints map, got %#v", opts["hints"])
	}
	if hints["ignoredError"] != true {
		t.Fatalf("hints[ignoredError] = %#v, want true", hints["ignoredError"])
	}
	if _, hasCLT := hints["compositeLiteralTypes"]; hasCLT {
		t.Fatalf("expected compositeLiteralTypes omitted by default, got %#v", hints["compositeLiteralTypes"])
	}
	if _, hasSC := opts["staticcheck"]; hasSC {
		t.Fatalf("expected staticcheck omitted by default, got %#v", opts["staticcheck"])
	}

	// Opt-in GoplsStaticcheck and GoplsCompositeLiteralTypes.
	optInCfg := GoplsConfig()
	optInCfg.GoplsStaticcheck = true
	optInCfg.GoplsCompositeLiteralTypes = true
	optInOpts := BuildGoplsSettings(optInCfg, []string{"-tags=integration"})
	if optInOpts["staticcheck"] != true {
		t.Fatalf("staticcheck = %#v, want true", optInOpts["staticcheck"])
	}
	optInHints, _ := optInOpts["hints"].(map[string]any)
	if optInHints["ignoredError"] != true {
		t.Fatalf("hints[ignoredError] = %#v, want true", optInHints["ignoredError"])
	}
	if optInHints["compositeLiteralTypes"] != true {
		t.Fatalf("hints[compositeLiteralTypes] = %#v, want true", optInHints["compositeLiteralTypes"])
	}

	// LightweightTagView must still disable staticcheck and omit hints even if opt-in flags are set.
	tagCfg := GoplsConfig()
	tagCfg.LightweightTagView = true
	tagCfg.GoplsStaticcheck = true
	tagCfg.GoplsCompositeLiteralTypes = true
	tagOpts := BuildGoplsSettings(tagCfg, []string{"-tags=wireinject"})
	if tagOpts["staticcheck"] != false {
		t.Fatalf("LightweightTagView staticcheck = %#v, want false", tagOpts["staticcheck"])
	}
	if _, hasHints := tagOpts["hints"]; hasHints {
		t.Fatalf("LightweightTagView expected hints omitted, got %#v", tagOpts["hints"])
	}
	if tagOpts["diagnosticsTrigger"] != "Save" {
		t.Fatalf("LightweightTagView diagnosticsTrigger = %#v, want Save", tagOpts["diagnosticsTrigger"])
	}

	// Runtime-only flags must not serialize into persisted ServerConfig JSON.
	rawCfg, err := json.Marshal(optInCfg)
	if err != nil {
		t.Fatalf("marshal ServerConfig: %v", err)
	}
	if strings.Contains(string(rawCfg), "GoplsStaticcheck") || strings.Contains(string(rawCfg), "GoplsCompositeLiteralTypes") {
		t.Fatalf("expected runtime gopls flags omitted from JSON, got %s", rawCfg)
	}
}

func TestInitializeDeclaresM1Capabilities(t *testing.T) {
	h := newPipeHarness(t, nil)

	initParamsCh := make(chan map[string]any, 1)
	go func() {
		for {
			msg, _, err := h.readFromClient()
			if err != nil {
				return
			}
			if msg.Method == "initialize" {
				var params map[string]any
				_ = json.Unmarshal(msg.Params, &params)
				initParamsCh <- params
				_ = h.replyResult(msg.ID, map[string]any{"capabilities": map[string]any{}})
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.client.initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	var params map[string]any
	select {
	case params = <-initParamsCh:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for initialize params")
	}

	caps, _ := params["capabilities"].(map[string]any)
	td, _ := caps["textDocument"].(map[string]any)
	for _, capName := range []string{"callHierarchy", "typeHierarchy", "selectionRange", "documentHighlight", "codeLens"} {
		entry, ok := td[capName].(map[string]any)
		if !ok {
			t.Fatalf("capabilities.textDocument.%s missing: %#v", capName, td)
		}
		if entry["dynamicRegistration"] != false {
			t.Fatalf("capabilities.textDocument.%s.dynamicRegistration = %#v, want false", capName, entry["dynamicRegistration"])
		}
	}

	win, _ := caps["window"].(map[string]any)
	if win["workDoneProgress"] != true {
		t.Fatalf("capabilities.window.workDoneProgress = %#v, want true", win["workDoneProgress"])
	}
	showMsg, _ := win["showMessage"].(map[string]any)
	actionItem, _ := showMsg["messageActionItem"].(map[string]any)
	if actionItem["additionalPropertiesSupport"] != false {
		t.Fatalf("capabilities.window.showMessage.messageActionItem.additionalPropertiesSupport = %#v, want false", actionItem["additionalPropertiesSupport"])
	}
	showDoc, _ := win["showDocument"].(map[string]any)
	if showDoc["support"] != true {
		t.Fatalf("capabilities.window.showDocument.support = %#v, want true", showDoc["support"])
	}
}

func TestClientM1RPCMethods(t *testing.T) {
	h := newPipeHarness(t, nil)

	const uri = "file:///workspace/main.go"
	r1 := Range{Start: Position{Line: 10, Character: 5}, End: Position{Line: 10, Character: 12}}
	r2 := Range{Start: Position{Line: 20, Character: 1}, End: Position{Line: 20, Character: 8}}
	rOuter := Range{Start: Position{Line: 8, Character: 0}, End: Position{Line: 25, Character: 1}}

	callItem := CallHierarchyItem{
		Name:           "HandleRequest",
		Kind:           12,
		Tags:           []int{1},
		Detail:         "pkg/server",
		URI:            uri,
		Range:          rOuter,
		SelectionRange: r1,
		Data:           json.RawMessage(`{"id":"fn-1"}`),
	}
	callerItem := CallHierarchyItem{
		Name:           "ServeHTTP",
		Kind:           6,
		URI:            uri,
		Range:          r2,
		SelectionRange: r2,
	}
	calleeItem := CallHierarchyItem{
		Name:           "writeJSON",
		Kind:           12,
		URI:            uri,
		Range:          r2,
		SelectionRange: r2,
	}
	typeItem := TypeHierarchyItem{
		Name:           "Handler",
		Kind:           11,
		Tags:           []int{1},
		Detail:         "net/http",
		URI:            uri,
		Range:          rOuter,
		SelectionRange: r1,
		Data:           json.RawMessage(`{"type":"iface"}`),
	}
	superItem := TypeHierarchyItem{
		Name:           "any",
		Kind:           11,
		URI:            uri,
		Range:          r1,
		SelectionRange: r1,
	}
	subItem := TypeHierarchyItem{
		Name:           "ServerMux",
		Kind:           23,
		URI:            uri,
		Range:          r2,
		SelectionRange: r2,
	}

	var (
		mu       sync.Mutex
		seenNull bool
	)

	go func() {
		for {
			msg, _, err := h.readFromClient()
			if err != nil {
				return
			}
			mu.Lock()
			returnNull := seenNull
			mu.Unlock()
			if returnNull {
				_ = h.replyResult(msg.ID, nil)
				continue
			}

			switch msg.Method {
			case "textDocument/prepareCallHierarchy":
				var p TextDocumentPositionParams
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.TextDocument.URI != uri || p.Position != r1.Start {
					t.Errorf("unexpected prepareCallHierarchy params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []CallHierarchyItem{callItem})
			case "callHierarchy/incomingCalls":
				var p struct {
					Item CallHierarchyItem `json:"item"`
				}
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.Item.Name != callItem.Name {
					t.Errorf("unexpected incomingCalls params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []CallHierarchyIncomingCall{{From: callerItem, FromRanges: []Range{r2}}})
			case "callHierarchy/outgoingCalls":
				var p struct {
					Item CallHierarchyItem `json:"item"`
				}
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.Item.Name != callItem.Name {
					t.Errorf("unexpected outgoingCalls params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []CallHierarchyOutgoingCall{{To: calleeItem, FromRanges: []Range{r1}}})
			case "textDocument/prepareTypeHierarchy":
				var p TextDocumentPositionParams
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.TextDocument.URI != uri || p.Position != r1.Start {
					t.Errorf("unexpected prepareTypeHierarchy params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []TypeHierarchyItem{typeItem})
			case "typeHierarchy/supertypes":
				var p struct {
					Item TypeHierarchyItem `json:"item"`
				}
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.Item.Name != typeItem.Name {
					t.Errorf("unexpected supertypes params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []TypeHierarchyItem{superItem})
			case "typeHierarchy/subtypes":
				var p struct {
					Item TypeHierarchyItem `json:"item"`
				}
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.Item.Name != typeItem.Name {
					t.Errorf("unexpected subtypes params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []TypeHierarchyItem{subItem})
			case "textDocument/selectionRange":
				var p struct {
					TextDocument TextDocumentIdentifier `json:"textDocument"`
					Positions    []Position             `json:"positions"`
				}
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.TextDocument.URI != uri || p.Positions == nil {
					t.Errorf("unexpected selectionRange params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []SelectionRange{
					{Range: r1, Parent: &SelectionRange{Range: rOuter}},
				})
			case "textDocument/documentHighlight":
				var p TextDocumentPositionParams
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.TextDocument.URI != uri || p.Position != r1.Start {
					t.Errorf("unexpected documentHighlight params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []DocumentHighlight{
					{Range: r1, Kind: HighlightWrite},
					{Range: r2, Kind: HighlightRead},
					{Range: rOuter, Kind: HighlightText},
				})
			case "textDocument/codeLens":
				var p struct {
					TextDocument TextDocumentIdentifier `json:"textDocument"`
				}
				if err := json.Unmarshal(msg.Params, &p); err != nil || p.TextDocument.URI != uri {
					t.Errorf("unexpected codeLens params: %s", msg.Params)
				}
				_ = h.replyResult(msg.ID, []CodeLens{
					{Range: r1, Data: json.RawMessage(`{"lens":"tidy"}`)},
				})
			case "codeLens/resolve":
				var lens CodeLens
				if err := json.Unmarshal(msg.Params, &lens); err != nil || string(lens.Data) != `{"lens":"tidy"}` {
					t.Errorf("unexpected codeLens/resolve params: %s", msg.Params)
				}
				lens.Command = &Command{
					Title:     "run go mod tidy",
					Command:   "gopls.tidy",
					Arguments: []any{map[string]any{"URIs": []string{uri}}},
				}
				_ = h.replyResult(msg.ID, lens)
			default:
				t.Errorf("unexpected RPC method: %s", msg.Method)
				_ = h.replyResult(msg.ID, nil)
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Call Hierarchy
	chItems, err := h.client.PrepareCallHierarchy(ctx, uri, r1.Start)
	if err != nil || len(chItems) != 1 || chItems[0].Name != "HandleRequest" || string(chItems[0].Data) != `{"id":"fn-1"}` || !slices.Equal(chItems[0].Tags, []int{1}) {
		t.Fatalf("PrepareCallHierarchy = (%+v, %v)", chItems, err)
	}
	inCalls, err := h.client.IncomingCalls(ctx, chItems[0])
	if err != nil || len(inCalls) != 1 || inCalls[0].From.Name != "ServeHTTP" || len(inCalls[0].FromRanges) != 1 || inCalls[0].FromRanges[0] != r2 {
		t.Fatalf("IncomingCalls = (%+v, %v)", inCalls, err)
	}
	outCalls, err := h.client.OutgoingCalls(ctx, chItems[0])
	if err != nil || len(outCalls) != 1 || outCalls[0].To.Name != "writeJSON" || len(outCalls[0].FromRanges) != 1 || outCalls[0].FromRanges[0] != r1 {
		t.Fatalf("OutgoingCalls = (%+v, %v)", outCalls, err)
	}

	// Type Hierarchy
	thItems, err := h.client.PrepareTypeHierarchy(ctx, uri, r1.Start)
	if err != nil || len(thItems) != 1 || thItems[0].Name != "Handler" || string(thItems[0].Data) != `{"type":"iface"}` {
		t.Fatalf("PrepareTypeHierarchy = (%+v, %v)", thItems, err)
	}
	supers, err := h.client.Supertypes(ctx, thItems[0])
	if err != nil || len(supers) != 1 || supers[0].Name != "any" {
		t.Fatalf("Supertypes = (%+v, %v)", supers, err)
	}
	subs, err := h.client.Subtypes(ctx, thItems[0])
	if err != nil || len(subs) != 1 || subs[0].Name != "ServerMux" {
		t.Fatalf("Subtypes = (%+v, %v)", subs, err)
	}

	// Selection Range (both non-empty and nil positions)
	selRanges, err := h.client.SelectionRange(ctx, uri, []Position{r1.Start})
	if err != nil || len(selRanges) != 1 || selRanges[0].Range != r1 || selRanges[0].Parent == nil || selRanges[0].Parent.Range != rOuter {
		t.Fatalf("SelectionRange = (%+v, %v)", selRanges, err)
	}
	if _, err := h.client.SelectionRange(ctx, uri, nil); err != nil {
		t.Fatalf("SelectionRange(nil) err = %v", err)
	}

	// Document Highlight
	highlights, err := h.client.DocumentHighlight(ctx, uri, r1.Start)
	if err != nil || len(highlights) != 3 {
		t.Fatalf("DocumentHighlight = (%+v, %v)", highlights, err)
	}
	if highlights[0].Kind != HighlightWrite || highlights[1].Kind != HighlightRead || highlights[2].Kind != HighlightText {
		t.Fatalf("unexpected DocumentHighlight kinds: %+v", highlights)
	}

	// CodeLens + CodeLensResolve
	lenses, err := h.client.CodeLens(ctx, uri)
	if err != nil || len(lenses) != 1 || lenses[0].Command != nil || string(lenses[0].Data) != `{"lens":"tidy"}` {
		t.Fatalf("CodeLens = (%+v, %v)", lenses, err)
	}
	resolved, err := h.client.CodeLensResolve(ctx, lenses[0])
	if err != nil || resolved == nil || resolved.Command == nil || resolved.Command.Command != "gopls.tidy" || resolved.Command.Title != "run go mod tidy" {
		t.Fatalf("CodeLensResolve = (%+v, %v)", resolved, err)
	}

	// Verify null responses decode cleanly without error.
	mu.Lock()
	seenNull = true
	mu.Unlock()

	if items, err := h.client.PrepareCallHierarchy(ctx, uri, r1.Start); err != nil || items != nil {
		t.Fatalf("PrepareCallHierarchy(null) = (%+v, %v), want (nil, nil)", items, err)
	}
	if calls, err := h.client.IncomingCalls(ctx, callItem); err != nil || calls != nil {
		t.Fatalf("IncomingCalls(null) = (%+v, %v), want (nil, nil)", calls, err)
	}
	if calls, err := h.client.OutgoingCalls(ctx, callItem); err != nil || calls != nil {
		t.Fatalf("OutgoingCalls(null) = (%+v, %v), want (nil, nil)", calls, err)
	}
	if items, err := h.client.PrepareTypeHierarchy(ctx, uri, r1.Start); err != nil || items != nil {
		t.Fatalf("PrepareTypeHierarchy(null) = (%+v, %v), want (nil, nil)", items, err)
	}
	if items, err := h.client.Supertypes(ctx, typeItem); err != nil || items != nil {
		t.Fatalf("Supertypes(null) = (%+v, %v), want (nil, nil)", items, err)
	}
	if items, err := h.client.Subtypes(ctx, typeItem); err != nil || items != nil {
		t.Fatalf("Subtypes(null) = (%+v, %v), want (nil, nil)", items, err)
	}
	if sr, err := h.client.SelectionRange(ctx, uri, []Position{r1.Start}); err != nil || sr != nil {
		t.Fatalf("SelectionRange(null) = (%+v, %v), want (nil, nil)", sr, err)
	}
	if dh, err := h.client.DocumentHighlight(ctx, uri, r1.Start); err != nil || dh != nil {
		t.Fatalf("DocumentHighlight(null) = (%+v, %v), want (nil, nil)", dh, err)
	}
	if cl, err := h.client.CodeLens(ctx, uri); err != nil || cl != nil {
		t.Fatalf("CodeLens(null) = (%+v, %v), want (nil, nil)", cl, err)
	}
	if res, err := h.client.CodeLensResolve(ctx, lenses[0]); err != nil || res == nil || res.Range != lenses[0].Range {
		t.Fatalf("CodeLensResolve(null) = (%+v, %v), want original lens", res, err)
	}
}

func TestShowMessageRequestNonBlockingAndReplies(t *testing.T) {
	diagCh := make(chan string, 1)
	h := newPipeHarness(t, func(uri string, diags []Diagnostic) {
		diagCh <- uri
	})

	// Capture every message sent by client (both RPC requests and replies to server requests).
	clientReplies := make(chan rpcMessage, 8)
	go func() {
		for {
			msg, _, err := h.readFromClient()
			if err != nil {
				return
			}
			if msg.Method == "textDocument/documentHighlight" {
				_ = h.replyResult(msg.ID, []DocumentHighlight{
					{Range: Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 4}}, Kind: HighlightRead},
				})
				continue
			}
			clientReplies <- msg
		}
	}()

	// 1. Slow handler must NOT block readLoop for concurrent responses or notifications.
	entered := make(chan struct{})
	release := make(chan struct{})
	var gotTitle string
	var gotType int
	var gotActions []string
	var gotMu sync.Mutex

	h.client.SetMessageRequestHandler(func(title string, msgType int, actions []string) (string, bool) {
		gotMu.Lock()
		gotTitle = title
		gotType = msgType
		gotActions = append([]string(nil), actions...)
		gotMu.Unlock()
		close(entered)
		<-release
		return "Run go mod tidy", true
	})

	reqID1 := json.RawMessage(`101`)
	params1, _ := json.Marshal(ShowMessageRequestParams{
		Type:    2,
		Message: "go.mod needs tidying",
		Actions: []MessageActionItem{{Title: "Run go mod tidy"}, {Title: "Dismiss"}},
	})
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID1,
		Method:  "window/showMessageRequest",
		Params:  params1,
	}); err != nil {
		t.Fatalf("send showMessageRequest: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatalf("handler was not invoked")
	}

	// While showMessageRequest handler is blocked, both a client RPC round-trip
	// and a server->client notification must still flow through readLoop cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	hl, err := h.client.DocumentHighlight(ctx, "file:///workspace/a.go", Position{Line: 1, Character: 1})
	if err != nil || len(hl) != 1 || hl[0].Kind != HighlightRead {
		t.Fatalf("concurrent DocumentHighlight blocked or failed while showMessageRequest pending: (%+v, %v)", hl, err)
	}

	diagParams, _ := json.Marshal(PublishDiagnosticsParams{URI: "file:///workspace/a.go", Diagnostics: []Diagnostic{}})
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/publishDiagnostics",
		Params:  diagParams,
	}); err != nil {
		t.Fatalf("send publishDiagnostics: %v", err)
	}
	select {
	case gotURI := <-diagCh:
		if gotURI != "file:///workspace/a.go" {
			t.Fatalf("diag URI = %q, want file:///workspace/a.go", gotURI)
		}
	case <-time.After(time.Second):
		t.Fatalf("publishDiagnostics blocked while showMessageRequest handler waited")
	}

	// Now unblock the handler and verify the selected MessageActionItem reply.
	close(release)
	var reply1 rpcMessage
	select {
	case reply1 = <-clientReplies:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for showMessageRequest reply")
	}
	if reply1.ID == nil || string(*reply1.ID) != "101" {
		t.Fatalf("reply1 ID = %v, want 101", reply1.ID)
	}
	var item MessageActionItem
	if err := json.Unmarshal(reply1.Result, &item); err != nil || item.Title != "Run go mod tidy" {
		t.Fatalf("reply1 result = %s, err = %v, want {title: Run go mod tidy}", reply1.Result, err)
	}
	gotMu.Lock()
	if gotTitle != "go.mod needs tidying" || gotType != 2 || !slices.Equal(gotActions, []string{"Run go mod tidy", "Dismiss"}) {
		t.Fatalf("handler received (%q, %d, %v)", gotTitle, gotType, gotActions)
	}
	gotMu.Unlock()

	// 2. Cancelled handler (ok=false) replies with JSON null.
	h.client.SetMessageRequestHandler(func(title string, msgType int, actions []string) (string, bool) {
		return "ignored", false
	})
	reqID2 := json.RawMessage(`102`)
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID2,
		Method:  "window/showMessageRequest",
		Params:  params1,
	}); err != nil {
		t.Fatalf("send showMessageRequest 2: %v", err)
	}
	select {
	case reply2 := <-clientReplies:
		if reply2.ID == nil || string(*reply2.ID) != "102" {
			t.Fatalf("reply2 ID = %v, want 102", reply2.ID)
		}
		if string(reply2.Result) != "null" {
			t.Fatalf("cancelled showMessageRequest result = %s, want null", reply2.Result)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for cancelled showMessageRequest reply")
	}

	// 3. Empty selection with ok=true also replies with JSON null.
	h.client.SetMessageRequestHandler(func(title string, msgType int, actions []string) (string, bool) {
		return "", true
	})
	reqID3 := json.RawMessage(`103`)
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID3,
		Method:  "window/showMessageRequest",
		Params:  params1,
	}); err != nil {
		t.Fatalf("send showMessageRequest 3: %v", err)
	}
	select {
	case reply3 := <-clientReplies:
		if string(reply3.Result) != "null" {
			t.Fatalf("empty-choice showMessageRequest result = %s, want null", reply3.Result)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for empty-choice showMessageRequest reply")
	}

	// 4. Nil handler replies with JSON null.
	h.client.SetMessageRequestHandler(nil)
	reqID4 := json.RawMessage(`104`)
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID4,
		Method:  "window/showMessageRequest",
		Params:  params1,
	}); err != nil {
		t.Fatalf("send showMessageRequest 4: %v", err)
	}
	select {
	case reply4 := <-clientReplies:
		if reply4.ID == nil || string(*reply4.ID) != "104" {
			t.Fatalf("reply4 ID = %v, want 104", reply4.ID)
		}
		if string(reply4.Result) != "null" {
			t.Fatalf("nil-handler showMessageRequest result = %s, want null", reply4.Result)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for nil-handler showMessageRequest reply")
	}
}

func TestShowDocumentHandler(t *testing.T) {
	h := newPipeHarness(t, nil)

	clientReplies := make(chan rpcMessage, 8)
	go func() {
		for {
			msg, _, err := h.readFromClient()
			if err != nil {
				return
			}
			if msg.Method == "textDocument/codeLens" {
				_ = h.replyResult(msg.ID, []CodeLens{})
				continue
			}
			clientReplies <- msg
		}
	}()

	// 1. Nil handler returns {success: false}.
	reqID1 := json.RawMessage(`201`)
	params1, _ := json.Marshal(ShowDocumentParams{
		URI:      "https://pkg.go.dev/fmt",
		External: true,
	})
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID1,
		Method:  "window/showDocument",
		Params:  params1,
	}); err != nil {
		t.Fatalf("send showDocument 1: %v", err)
	}
	select {
	case reply1 := <-clientReplies:
		if reply1.ID == nil || string(*reply1.ID) != "201" {
			t.Fatalf("reply1 ID = %v, want 201", reply1.ID)
		}
		var res ShowDocumentResult
		if err := json.Unmarshal(reply1.Result, &res); err != nil || res.Success {
			t.Fatalf("nil-handler showDocument result = %s, err = %v, want {success:false}", reply1.Result, err)
		}
		if !strings.Contains(string(reply1.Result), `"success":false`) {
			t.Fatalf("expected explicit success:false in JSON, got %s", reply1.Result)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for nil-handler showDocument reply")
	}

	// 2. Registered handler receives URI, external, selection, runs non-blockingly, and returns {success: true}.
	entered := make(chan struct{})
	release := make(chan struct{})
	var (
		gotMu       sync.Mutex
		gotURI      string
		gotExternal bool
		gotSel      *Range
	)
	h.client.SetShowDocumentHandler(func(uri string, external bool, sel *Range) bool {
		gotMu.Lock()
		gotURI = uri
		gotExternal = external
		gotSel = sel
		gotMu.Unlock()
		close(entered)
		<-release
		return true
	})

	wantSel := &Range{Start: Position{Line: 5, Character: 2}, End: Position{Line: 5, Character: 10}}
	reqID2 := json.RawMessage(`202`)
	params2, _ := json.Marshal(ShowDocumentParams{
		URI:       "file:///workspace/foo.go",
		External:  false,
		TakeFocus: true,
		Selection: wantSel,
	})
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID2,
		Method:  "window/showDocument",
		Params:  params2,
	}); err != nil {
		t.Fatalf("send showDocument 2: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatalf("showDocument handler was not invoked")
	}

	// Verify readLoop is not blocked while showDocument handler waits.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := h.client.CodeLens(ctx, "file:///workspace/foo.go"); err != nil {
		t.Fatalf("concurrent CodeLens blocked while showDocument pending: %v", err)
	}

	close(release)
	select {
	case reply2 := <-clientReplies:
		if reply2.ID == nil || string(*reply2.ID) != "202" {
			t.Fatalf("reply2 ID = %v, want 202", reply2.ID)
		}
		var res ShowDocumentResult
		if err := json.Unmarshal(reply2.Result, &res); err != nil || !res.Success {
			t.Fatalf("showDocument result = %s, err = %v, want {success:true}", reply2.Result, err)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for showDocument reply 2")
	}

	gotMu.Lock()
	if gotURI != "file:///workspace/foo.go" || gotExternal || gotSel == nil || *gotSel != *wantSel {
		t.Fatalf("showDocument handler received (%q, %v, %+v), want (%q, false, %+v)", gotURI, gotExternal, gotSel, "file:///workspace/foo.go", wantSel)
	}
	gotMu.Unlock()

	// 3. Handler returning false replies with {success: false}.
	h.client.SetShowDocumentHandler(func(uri string, external bool, sel *Range) bool {
		return false
	})
	reqID3 := json.RawMessage(`203`)
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID3,
		Method:  "window/showDocument",
		Params:  params1,
	}); err != nil {
		t.Fatalf("send showDocument 3: %v", err)
	}
	select {
	case reply3 := <-clientReplies:
		var res ShowDocumentResult
		if err := json.Unmarshal(reply3.Result, &res); err != nil || res.Success {
			t.Fatalf("showDocument false result = %s, err = %v, want {success:false}", reply3.Result, err)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for showDocument reply 3")
	}
}

func TestAsyncServerRequestSkipsReplyWhenClientClosed(t *testing.T) {
	h := newPipeHarness(t, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	h.client.SetMessageRequestHandler(func(title string, msgType int, actions []string) (string, bool) {
		close(entered)
		<-release
		defer close(done)
		return "OK", true
	})

	reqID := json.RawMessage(`301`)
	params, _ := json.Marshal(ShowMessageRequestParams{
		Type:    3,
		Message: "proceed?",
		Actions: []MessageActionItem{{Title: "OK"}},
	})
	if err := h.sendToClient(rpcMessage{
		JSONRPC: "2.0",
		ID:      &reqID,
		Method:  "window/showMessageRequest",
		Params:  params,
	}); err != nil {
		t.Fatalf("send showMessageRequest: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatalf("handler was not invoked")
	}

	// Mark client closed and close pipes before releasing handler.
	h.client.closed.Store(true)
	_ = h.cliWrite.Close()
	close(release)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("handler did not complete")
	}
}
