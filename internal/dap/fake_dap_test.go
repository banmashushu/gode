package dap

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSourceBreakpoint struct {
	Line         int    `json:"line"`
	Condition    string `json:"condition,omitempty"`
	HitCondition string `json:"hitCondition,omitempty"`
	LogMessage   string `json:"logMessage,omitempty"`
}

type fakeEvalCall struct {
	Expression string `json:"expression"`
	FrameID    int    `json:"frameId"`
	Context    string `json:"context"`
}

type fakeEvalResult struct {
	Result             string
	Type               string
	VariablesReference int
	Err                string
}

type fakeSetVarCall struct {
	VariablesReference int    `json:"variablesReference"`
	Name               string `json:"name"`
	Value              string `json:"value"`
}

type fakeScope struct {
	Name               string `json:"name"`
	VariablesReference int    `json:"variablesReference"`
}

type fakeVariable struct {
	Name               string `json:"name"`
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	EvaluateName       string `json:"evaluateName,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

type fakeFrame struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// fakeDAP is an in-memory DAP peer standing in for `dlv dap`, so Client behavior
// that depends on message ordering can be tested deterministically without Delve.
type fakeDAP struct {
	t       *testing.T
	conn    net.Conn
	writeMu sync.Mutex
	seq     int

	mu                   sync.Mutex
	reqs                 []dapMessage
	bpByPath             map[string][]fakeSourceBreakpoint
	bpHistory            map[string][][]fakeSourceBreakpoint
	exceptionFilterCalls [][]string
	evalCalls            []fakeEvalCall
	setVarCalls          []fakeSetVarCall

	// Optional stateful mock data used by handleStandard.
	pendingLaunch      *dapMessage
	exceptionFilterErr string
	setVarErr          string
	threads            []Goroutine
	frames             []fakeFrame
	framesByThread     map[int][]fakeFrame
	scopesByFrame      map[int][]fakeScope
	varsByRef          map[int][]fakeVariable
	evalResults        map[string]fakeEvalResult
	evalByFrame        map[int]map[string]fakeEvalResult
	onEvaluate         func(f *fakeDAP, req dapMessage, call fakeEvalCall)

	got chan dapMessage

	// handle is invoked on the reader goroutine for every request and must not
	// block; it replies via f.reply (possibly later, from another goroutine).
	handle func(f *fakeDAP, req dapMessage)
}

// noCloseConn ignores Close so responses can still reach the Client after it
// closed its side, mimicking dlv answering in-flight requests during teardown.
type noCloseConn struct{ net.Conn }

func (noCloseConn) Close() error { return nil }

// newFakeClient returns a Client connected to a fakeDAP. When handle is nil,
// fakeDAP uses handleStandard (supporting setBreakpoints, setExceptionBreakpoints,
// setVariable, evaluate, scopes, variables, threads, stackTrace, and handshake).
// When keepOpen is true, Client.Close does not sever the connection (the test cleanup does).
func newFakeClient(t *testing.T, cfg LaunchConfig, keepOpen bool, onChange func(Snapshot), handle func(f *fakeDAP, req dapMessage)) (*Client, *fakeDAP) {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() {
		_ = clientSide.Close()
		_ = serverSide.Close()
	})
	f := &fakeDAP{
		t:         t,
		conn:      serverSide,
		bpByPath:  make(map[string][]fakeSourceBreakpoint),
		bpHistory: make(map[string][][]fakeSourceBreakpoint),
		got:       make(chan dapMessage, 256),
		handle:    handle,
	}
	if f.handle == nil {
		f.handle = (*fakeDAP).handleStandard
	}
	var conn net.Conn = clientSide
	if keepOpen {
		conn = noCloseConn{clientSide}
	}
	c := newClient(t.TempDir(), cfg, nil, conn, "", onChange)
	go c.readLoop()
	go f.serve()
	return c, f
}

func (f *fakeDAP) serve() {
	br := bufio.NewReader(f.conn)
	for {
		n := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
				n, _ = strconv.Atoi(v)
			}
		}
		if n <= 0 {
			continue
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		var msg dapMessage
		if json.Unmarshal(buf, &msg) != nil {
			continue
		}
		f.recordRequest(msg)
		select {
		case f.got <- msg:
		default:
		}
		f.handle(f, msg)
	}
}

func (f *fakeDAP) recordRequest(msg dapMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, msg)
	switch msg.Command {
	case "setBreakpoints":
		var args struct {
			Source struct {
				Path string `json:"path"`
			} `json:"source"`
			Breakpoints []fakeSourceBreakpoint `json:"breakpoints"`
		}
		if json.Unmarshal(msg.Arguments, &args) == nil {
			copied := make([]fakeSourceBreakpoint, len(args.Breakpoints))
			copy(copied, args.Breakpoints)
			f.bpByPath[args.Source.Path] = copied
			f.bpHistory[args.Source.Path] = append(f.bpHistory[args.Source.Path], copied)
		}
	case "setExceptionBreakpoints":
		var args struct {
			Filters []string `json:"filters"`
		}
		if json.Unmarshal(msg.Arguments, &args) == nil {
			copied := make([]string, len(args.Filters))
			copy(copied, args.Filters)
			f.exceptionFilterCalls = append(f.exceptionFilterCalls, copied)
		}
	case "evaluate":
		var args fakeEvalCall
		if json.Unmarshal(msg.Arguments, &args) == nil {
			f.evalCalls = append(f.evalCalls, args)
		}
	case "setVariable":
		var args fakeSetVarCall
		if json.Unmarshal(msg.Arguments, &args) == nil {
			f.setVarCalls = append(f.setVarCalls, args)
		}
	}
}

func (f *fakeDAP) handleStandard(req dapMessage) {
	switch req.Command {
	case "initialize":
		f.reply(req, true, map[string]any{
			"supportsSetVariable":               true,
			"supportsHitConditionalBreakpoints": true,
			"supportsLogPoints":                 true,
		})
	case "launch", "attach":
		f.mu.Lock()
		reqCopy := req
		f.pendingLaunch = &reqCopy
		f.mu.Unlock()
		f.event("initialized", nil)
	case "configurationDone":
		f.mu.Lock()
		launchReq := f.pendingLaunch
		f.pendingLaunch = nil
		f.mu.Unlock()
		f.reply(req, true, nil)
		if launchReq != nil {
			f.reply(*launchReq, true, nil)
		}
	case "setBreakpoints":
		var args struct {
			Breakpoints []fakeSourceBreakpoint `json:"breakpoints"`
		}
		_ = json.Unmarshal(req.Arguments, &args)
		verified := make([]map[string]any, 0, len(args.Breakpoints))
		for _, bp := range args.Breakpoints {
			verified = append(verified, map[string]any{"verified": true, "line": bp.Line})
		}
		f.reply(req, true, map[string]any{"breakpoints": verified})
	case "setExceptionBreakpoints":
		f.mu.Lock()
		errMsg := f.exceptionFilterErr
		f.mu.Unlock()
		if errMsg != "" {
			f.replyError(req, errMsg)
			return
		}
		f.reply(req, true, nil)
	case "threads":
		f.mu.Lock()
		threads := append([]Goroutine(nil), f.threads...)
		f.mu.Unlock()
		f.reply(req, true, map[string]any{"threads": threads})
	case "stackTrace":
		var args struct {
			ThreadID int `json:"threadId"`
		}
		_ = json.Unmarshal(req.Arguments, &args)
		f.mu.Lock()
		var frames []fakeFrame
		if f.framesByThread != nil {
			frames = append([]fakeFrame(nil), f.framesByThread[args.ThreadID]...)
		}
		if len(frames) == 0 {
			frames = append([]fakeFrame(nil), f.frames...)
		}
		f.mu.Unlock()
		wireFrames := make([]map[string]any, 0, len(frames))
		for _, fr := range frames {
			wireFrames = append(wireFrames, map[string]any{
				"id":     fr.ID,
				"name":   fr.Name,
				"line":   fr.Line,
				"column": fr.Column,
				"source": map[string]any{"path": fr.Path},
			})
		}
		f.reply(req, true, map[string]any{"stackFrames": wireFrames})
	case "scopes":
		var args struct {
			FrameID int `json:"frameId"`
		}
		_ = json.Unmarshal(req.Arguments, &args)
		f.mu.Lock()
		scopes := append([]fakeScope(nil), f.scopesByFrame[args.FrameID]...)
		f.mu.Unlock()
		f.reply(req, true, map[string]any{"scopes": scopes})
	case "variables":
		var args struct {
			VariablesReference int `json:"variablesReference"`
		}
		_ = json.Unmarshal(req.Arguments, &args)
		f.mu.Lock()
		vars := append([]fakeVariable(nil), f.varsByRef[args.VariablesReference]...)
		f.mu.Unlock()
		f.reply(req, true, map[string]any{"variables": vars})
	case "evaluate":
		var args fakeEvalCall
		_ = json.Unmarshal(req.Arguments, &args)
		f.mu.Lock()
		onEval := f.onEvaluate
		var res fakeEvalResult
		var ok bool
		if f.evalByFrame != nil {
			if fm := f.evalByFrame[args.FrameID]; fm != nil {
				res, ok = fm[args.Expression]
			}
		}
		if !ok && f.evalResults != nil {
			res, ok = f.evalResults[args.Expression]
		}
		hasConfiguredEval := f.evalByFrame != nil || f.evalResults != nil
		f.mu.Unlock()
		if onEval != nil {
			onEval(f, req, args)
			return
		}
		if ok {
			if res.Err != "" {
				f.replyError(req, res.Err)
				return
			}
			f.reply(req, true, map[string]any{
				"result":             res.Result,
				"type":               res.Type,
				"variablesReference": res.VariablesReference,
			})
			return
		}
		if hasConfiguredEval {
			f.replyError(req, "unknown expression: "+args.Expression)
			return
		}
		f.reply(req, true, map[string]any{"result": "", "type": ""})
	case "setVariable":
		var args fakeSetVarCall
		_ = json.Unmarshal(req.Arguments, &args)
		f.mu.Lock()
		errMsg := f.setVarErr
		var updated fakeVariable
		found := false
		hasStore := f.varsByRef != nil
		if errMsg == "" && hasStore {
			vars := f.varsByRef[args.VariablesReference]
			for i := range vars {
				if vars[i].Name == args.Name {
					vars[i].Value = args.Value
					updated = vars[i]
					found = true
					break
				}
			}
			if found {
				f.varsByRef[args.VariablesReference] = vars
			}
		}
		f.mu.Unlock()
		if errMsg != "" {
			f.replyError(req, errMsg)
			return
		}
		if found {
			f.reply(req, true, map[string]any{
				"value":              updated.Value,
				"type":               updated.Type,
				"variablesReference": updated.VariablesReference,
			})
			return
		}
		if hasStore {
			f.replyError(req, fmt.Sprintf("variable %q not found in ref %d", args.Name, args.VariablesReference))
			return
		}
		f.reply(req, true, map[string]any{"value": args.Value})
	default:
		f.reply(req, true, nil)
	}
}

func (f *fakeDAP) write(msg dapMessage) {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	f.seq++
	msg.Seq = f.seq
	body, _ := json.Marshal(msg)
	_, _ = fmt.Fprintf(f.conn, "Content-Length: %d\r\n\r\n%s", len(body), body)
}

func (f *fakeDAP) reply(req dapMessage, success bool, body any) {
	var raw json.RawMessage
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	f.write(dapMessage{Type: "response", Command: req.Command, RequestSeq: req.Seq, Success: success, Body: raw})
}

func (f *fakeDAP) replyError(req dapMessage, message string) {
	f.write(dapMessage{
		Type:       "response",
		Command:    req.Command,
		RequestSeq: req.Seq,
		Success:    false,
		Message:    message,
	})
}

func (f *fakeDAP) event(name string, body any) {
	var raw json.RawMessage
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	f.write(dapMessage{Type: "event", Event: name, Body: raw})
}

// waitRequest blocks until the client sends a request with the given command.
func (f *fakeDAP) waitRequest(command string, timeout time.Duration) dapMessage {
	f.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg := <-f.got:
			if msg.Command == command {
				return msg
			}
		case <-deadline:
			f.t.Fatalf("timed out waiting for %q request", command)
			return dapMessage{}
		}
	}
}

// requests returns the requests received so far with the given command.
func (f *fakeDAP) requests(command string) []dapMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []dapMessage
	for _, m := range f.reqs {
		if m.Command == command {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeDAP) allCommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.reqs))
	for i, m := range f.reqs {
		out[i] = m.Command
	}
	return out
}

func (f *fakeDAP) lastBreakpoints(path string) []fakeSourceBreakpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	bps := f.bpByPath[path]
	out := make([]fakeSourceBreakpoint, len(bps))
	copy(out, bps)
	return out
}

func (f *fakeDAP) breakpointCalls(path string) [][]fakeSourceBreakpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	hist := f.bpHistory[path]
	out := make([][]fakeSourceBreakpoint, len(hist))
	for i, bps := range hist {
		cp := make([]fakeSourceBreakpoint, len(bps))
		copy(cp, bps)
		out[i] = cp
	}
	return out
}

func (f *fakeDAP) allExceptionFilterCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.exceptionFilterCalls))
	for i, filters := range f.exceptionFilterCalls {
		cp := make([]string, len(filters))
		copy(cp, filters)
		out[i] = cp
	}
	return out
}

func (f *fakeDAP) allEvalCalls() []fakeEvalCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeEvalCall, len(f.evalCalls))
	copy(out, f.evalCalls)
	return out
}

func (f *fakeDAP) allSetVarCalls() []fakeSetVarCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeSetVarCall, len(f.setVarCalls))
	copy(out, f.setVarCalls)
	return out
}
