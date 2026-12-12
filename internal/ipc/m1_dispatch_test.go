package ipc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gode/internal/dap"
	"gode/internal/engine"
)

type m1MockService struct {
	engine.Service

	callHierPath      string
	callHierLine      int
	callHierCol       int
	callHierDirection string
	callHierMaxDepth  int
	callHierRes       []engine.HierarchyNode

	typeHierPath      string
	typeHierLine      int
	typeHierCol       int
	typeHierDirection string
	typeHierMaxDepth  int
	typeHierRes       []engine.HierarchyNode

	setVarParentRef int
	setVarName      string
	setVarValue     string
	setVarRes       dap.Variable

	watches          []string
	breakpointsMuted bool
	exceptionFilters []string

	bpUpdatePath         string
	bpUpdateLine         int
	bpUpdateEnabled      *bool
	bpUpdateCondition    string
	bpUpdateHitCondition string
	bpUpdateLogMessage   string
}

func (m *m1MockService) CallHierarchy(_ context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	m.callHierPath = path
	m.callHierLine = line
	m.callHierCol = col
	m.callHierDirection = direction
	m.callHierMaxDepth = maxDepth
	return m.callHierRes, nil
}

func (m *m1MockService) TypeHierarchy(_ context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	m.typeHierPath = path
	m.typeHierLine = line
	m.typeHierCol = col
	m.typeHierDirection = direction
	m.typeHierMaxDepth = maxDepth
	return m.typeHierRes, nil
}

func (m *m1MockService) DebugSetVariable(_ context.Context, parentRef int, name, value string) (dap.Variable, error) {
	m.setVarParentRef = parentRef
	m.setVarName = name
	m.setVarValue = value
	return m.setVarRes, nil
}

func (m *m1MockService) DebugWatches(_ context.Context) ([]string, error) {
	return append([]string(nil), m.watches...), nil
}

func (m *m1MockService) DebugSetWatches(_ context.Context, exprs []string) (*dap.Snapshot, error) {
	m.watches = append([]string(nil), exprs...)
	vars := make([]dap.Variable, 0, len(exprs))
	for _, expr := range exprs {
		vars = append(vars, dap.Variable{Name: expr, Value: "eval(" + expr + ")"})
	}
	return &dap.Snapshot{
		State:   "paused",
		Watches: vars,
	}, nil
}

func (m *m1MockService) DebugSetBreakpointsMuted(_ context.Context, muted bool) (*dap.Snapshot, error) {
	m.breakpointsMuted = muted
	return &dap.Snapshot{
		State:            "paused",
		BreakpointsMuted: muted,
	}, nil
}

func (m *m1MockService) DebugSetExceptionFilters(_ context.Context, filters []string) (*dap.Snapshot, error) {
	m.exceptionFilters = append([]string(nil), filters...)
	return &dap.Snapshot{
		State:            "paused",
		ExceptionFilters: append([]string(nil), filters...),
	}, nil
}

func (m *m1MockService) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	m.bpUpdatePath = path
	m.bpUpdateLine = line
	if enabled != nil {
		v := *enabled
		m.bpUpdateEnabled = &v
	} else {
		m.bpUpdateEnabled = nil
	}
	m.bpUpdateCondition = condition
	m.bpUpdateHitCondition = hitCondition
	m.bpUpdateLogMessage = logMessage
	return nil
}

type basicMockService struct {
	engine.Service
}

func newInMemoryIPCClient(svc engine.Service) (*Server, *Client) {
	srv := &Server{svc: svc}
	cli := &Client{
		sockPath: "/tmp/in-memory-gode.sock",
		httpCli: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				srv.handleRPC(rec, req)
				return rec.Result(), nil
			}),
		},
	}
	return srv, cli
}

func TestM1RPCDispatchAndClientRoundTrip(t *testing.T) {
	mock := &m1MockService{
		callHierRes: []engine.HierarchyNode{
			{
				Key:     "file:///ws/main.go:10:Serve",
				Name:    "Serve",
				Kind:    "function",
				Path:    "/ws/main.go",
				RelPath: "main.go",
				Line:    10,
				Col:     6,
				Children: []engine.HierarchyNode{
					{
						Key:     "file:///ws/main.go:2:main",
						Name:    "main",
						Kind:    "function",
						Path:    "/ws/main.go",
						RelPath: "main.go",
						Line:    2,
						Col:     6,
						CallSites: []engine.LocationInfo{
							{Path: "/ws/main.go", RelPath: "main.go", Line: 3, Col: 2},
						},
					},
				},
			},
		},
		typeHierRes: []engine.HierarchyNode{
			{
				Key:     "file:///ws/greeter.go:5:Greeter",
				Name:    "Greeter",
				Kind:    "interface",
				Path:    "/ws/greeter.go",
				RelPath: "greeter.go",
				Line:    5,
				Col:     6,
				Children: []engine.HierarchyNode{
					{
						Key:     "file:///ws/greeter.go:9:EnglishGreeter",
						Name:    "EnglishGreeter",
						Kind:    "struct",
						Path:    "/ws/greeter.go",
						RelPath: "greeter.go",
						Line:    9,
						Col:     6,
					},
				},
			},
		},
		setVarRes: dap.Variable{
			Name:      "count",
			Value:     "42",
			Type:      "int",
			ParentRef: 7,
		},
		watches: []string{"x", "len(items)"},
	}

	srv, cli := newInMemoryIPCClient(mock)
	ctx := context.Background()

	// 1. CallHierarchy
	calls, err := cli.CallHierarchy(ctx, "main.go", 10, 6, "incoming", 3)
	if err != nil {
		t.Fatalf("CallHierarchy: %v", err)
	}
	if mock.callHierPath != "main.go" || mock.callHierLine != 10 || mock.callHierCol != 6 || mock.callHierDirection != "incoming" || mock.callHierMaxDepth != 3 {
		t.Fatalf("CallHierarchy args mismatch: path=%q line=%d col=%d dir=%q depth=%d",
			mock.callHierPath, mock.callHierLine, mock.callHierCol, mock.callHierDirection, mock.callHierMaxDepth)
	}
	if !reflect.DeepEqual(calls, mock.callHierRes) {
		t.Fatalf("CallHierarchy result mismatch:\ngot:  %+v\nwant: %+v", calls, mock.callHierRes)
	}

	// 2. TypeHierarchy
	types, err := cli.TypeHierarchy(ctx, "greeter.go", 5, 6, "subtypes", 2)
	if err != nil {
		t.Fatalf("TypeHierarchy: %v", err)
	}
	if mock.typeHierPath != "greeter.go" || mock.typeHierLine != 5 || mock.typeHierCol != 6 || mock.typeHierDirection != "subtypes" || mock.typeHierMaxDepth != 2 {
		t.Fatalf("TypeHierarchy args mismatch: path=%q line=%d col=%d dir=%q depth=%d",
			mock.typeHierPath, mock.typeHierLine, mock.typeHierCol, mock.typeHierDirection, mock.typeHierMaxDepth)
	}
	if !reflect.DeepEqual(types, mock.typeHierRes) {
		t.Fatalf("TypeHierarchy result mismatch:\ngot:  %+v\nwant: %+v", types, mock.typeHierRes)
	}

	// 3. DebugSetVariable
	v, err := cli.DebugSetVariable(ctx, 7, "count", "42")
	if err != nil {
		t.Fatalf("DebugSetVariable: %v", err)
	}
	if mock.setVarParentRef != 7 || mock.setVarName != "count" || mock.setVarValue != "42" {
		t.Fatalf("DebugSetVariable args mismatch: ref=%d name=%q val=%q", mock.setVarParentRef, mock.setVarName, mock.setVarValue)
	}
	if v != mock.setVarRes {
		t.Fatalf("DebugSetVariable result mismatch: got %+v want %+v", v, mock.setVarRes)
	}

	// 4. DebugWatches & DebugSetWatches
	gotWatches, err := cli.DebugWatches(ctx)
	if err != nil {
		t.Fatalf("DebugWatches: %v", err)
	}
	if !reflect.DeepEqual(gotWatches, []string{"x", "len(items)"}) {
		t.Fatalf("DebugWatches mismatch: %v", gotWatches)
	}
	snap, err := cli.DebugSetWatches(ctx, []string{"a + b", "sum"})
	if err != nil {
		t.Fatalf("DebugSetWatches: %v", err)
	}
	if !reflect.DeepEqual(mock.watches, []string{"a + b", "sum"}) {
		t.Fatalf("DebugSetWatches stored watches mismatch: %v", mock.watches)
	}
	if snap == nil || len(snap.Watches) != 2 || snap.Watches[0].Value != "eval(a + b)" {
		t.Fatalf("DebugSetWatches snapshot mismatch: %+v", snap)
	}

	// 5. DebugSetBreakpointsMuted
	snap, err = cli.DebugSetBreakpointsMuted(ctx, true)
	if err != nil {
		t.Fatalf("DebugSetBreakpointsMuted: %v", err)
	}
	if !mock.breakpointsMuted || snap == nil || !snap.BreakpointsMuted {
		t.Fatalf("DebugSetBreakpointsMuted mismatch: mock=%v snap=%+v", mock.breakpointsMuted, snap)
	}

	// 6. DebugSetExceptionFilters
	snap, err = cli.DebugSetExceptionFilters(ctx, []string{"panic", "fatal"})
	if err != nil {
		t.Fatalf("DebugSetExceptionFilters: %v", err)
	}
	if !reflect.DeepEqual(mock.exceptionFilters, []string{"panic", "fatal"}) || snap == nil || !reflect.DeepEqual(snap.ExceptionFilters, []string{"panic", "fatal"}) {
		t.Fatalf("DebugSetExceptionFilters mismatch: mock=%v snap=%+v", mock.exceptionFilters, snap)
	}

	// 7. UpdateBreakpointSpec
	disabled := false
	if err := cli.UpdateBreakpointSpec("main.go", 12, &disabled, "x > 0", "== 3", "hit {x}"); err != nil {
		t.Fatalf("UpdateBreakpointSpec: %v", err)
	}
	if mock.bpUpdatePath != "main.go" || mock.bpUpdateLine != 12 || mock.bpUpdateEnabled == nil || *mock.bpUpdateEnabled != false ||
		mock.bpUpdateCondition != "x > 0" || mock.bpUpdateHitCondition != "== 3" || mock.bpUpdateLogMessage != "hit {x}" {
		t.Fatalf("UpdateBreakpointSpec args mismatch: %+v", mock)
	}

	// 8. Direct dispatch rejects malformed JSON cleanly.
	if _, err := srv.dispatch(ctx, "call_hierarchy", json.RawMessage(`{invalid`)); err == nil {
		t.Fatalf("expected error on malformed JSON in dispatch")
	}
}

func TestM1RPCDispatchUnsupportedBackend(t *testing.T) {
	srv := &Server{svc: &basicMockService{}}
	ctx := context.Background()

	cases := []struct {
		method string
		params string
	}{
		{"call_hierarchy", `{"Path":"main.go","Line":1,"Col":1}`},
		{"type_hierarchy", `{"Path":"main.go","Line":1,"Col":1}`},
		{"debug_set_variable", `{"ParentRef":1,"Name":"x","Value":"2"}`},
		{"debug_watches", `{}`},
		{"debug_set_watches", `{"Exprs":["x"]}`},
		{"debug_set_breakpoints_muted", `{"Muted":true}`},
		{"debug_set_exception_filters", `{"Filters":["panic"]}`},
		{"update_breakpoint_spec", `{"Path":"main.go","Line":5}`},
	}

	for _, tc := range cases {
		_, err := srv.dispatch(ctx, tc.method, json.RawMessage(tc.params))
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not supported") {
			t.Errorf("dispatch(%s) on unsupported backend = %v, want 'not supported' error", tc.method, err)
		}
	}
}

func TestAutoAttachDelegatesM1Interfaces(t *testing.T) {
	mock := &m1MockService{
		callHierRes: []engine.HierarchyNode{{Key: "k1", Name: "Foo", Line: 4, Col: 6}},
		typeHierRes: []engine.HierarchyNode{{Key: "k2", Name: "Bar", Line: 8, Col: 6}},
		setVarRes:   dap.Variable{Name: "n", Value: "10", ParentRef: 3},
		watches:     []string{"n"},
	}
	_, cli := newInMemoryIPCClient(mock)
	auto := &AutoAttachService{
		rootDir:  t.TempDir(),
		fallback: &basicMockService{},
		gui:      cli,
	}
	defer auto.Close()

	ctx := context.Background()
	if nodes, err := auto.CallHierarchy(ctx, "a.go", 4, 6, "outgoing", 2); err != nil || len(nodes) != 1 || nodes[0].Name != "Foo" {
		t.Fatalf("AutoAttach.CallHierarchy = (%+v, %v)", nodes, err)
	}
	if nodes, err := auto.TypeHierarchy(ctx, "a.go", 8, 6, "supertypes", 2); err != nil || len(nodes) != 1 || nodes[0].Name != "Bar" {
		t.Fatalf("AutoAttach.TypeHierarchy = (%+v, %v)", nodes, err)
	}
	if v, err := auto.DebugSetVariable(ctx, 3, "n", "10"); err != nil || v.Value != "10" {
		t.Fatalf("AutoAttach.DebugSetVariable = (%+v, %v)", v, err)
	}
	if w, err := auto.DebugWatches(ctx); err != nil || !reflect.DeepEqual(w, []string{"n"}) {
		t.Fatalf("AutoAttach.DebugWatches = (%v, %v)", w, err)
	}
	if snap, err := auto.DebugSetWatches(ctx, []string{"n + 1"}); err != nil || snap == nil || len(snap.Watches) != 1 {
		t.Fatalf("AutoAttach.DebugSetWatches = (%+v, %v)", snap, err)
	}
	if snap, err := auto.DebugSetBreakpointsMuted(ctx, true); err != nil || snap == nil || !snap.BreakpointsMuted {
		t.Fatalf("AutoAttach.DebugSetBreakpointsMuted = (%+v, %v)", snap, err)
	}
	if snap, err := auto.DebugSetExceptionFilters(ctx, []string{"panic"}); err != nil || snap == nil || len(snap.ExceptionFilters) != 1 {
		t.Fatalf("AutoAttach.DebugSetExceptionFilters = (%+v, %v)", snap, err)
	}
	enabled := true
	if err := auto.UpdateBreakpointSpec("a.go", 9, &enabled, "n > 0", "2", "log"); err != nil {
		t.Fatalf("AutoAttach.UpdateBreakpointSpec: %v", err)
	}
}
