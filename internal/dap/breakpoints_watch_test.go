package dap

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func boolPtr(v bool) *bool { return &v }

func waitForSnapshot(t *testing.T, ch <-chan Snapshot, timeout time.Duration, pred func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case s := <-ch:
			if pred(s) {
				return s
			}
		case <-deadline:
			t.Fatalf("timed out waiting for expected snapshot")
			return Snapshot{}
		}
	}
}

func TestSetBreakpointsEnabledHitConditionLogMessage(t *testing.T) {
	if !(BreakpointSpec{Line: 1}).IsEnabled() {
		t.Fatalf("nil Enabled must default to true")
	}
	if !(BreakpointSpec{Line: 1, Enabled: boolPtr(true)}).IsEnabled() {
		t.Fatalf("Enabled=true must report true")
	}
	if (BreakpointSpec{Line: 1, Enabled: boolPtr(false)}).IsEnabled() {
		t.Fatalf("Enabled=false must report false")
	}

	c, f := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, nil, nil)
	defer func() { _ = c.Close() }()

	filePath := filepath.Join(c.rootDir, "main.go")
	specs := []BreakpointSpec{
		{
			Line:         10,
			Condition:    "i > 5",
			HitCondition: "== 3",
			LogMessage:   "hit i={i}",
		},
		{
			Line:         20,
			Enabled:      boolPtr(false),
			Condition:    "shouldSkip",
			HitCondition: ">= 2",
			LogMessage:   "skipped",
		},
		{
			Line:    30,
			Enabled: boolPtr(true),
		},
	}

	ctx := context.Background()
	if err := c.SetBreakpoints(ctx, filePath, specs); err != nil {
		t.Fatalf("SetBreakpoints: %v", err)
	}

	got := f.lastBreakpoints(filePath)
	want := []fakeSourceBreakpoint{
		{Line: 10, Condition: "i > 5", HitCondition: "== 3", LogMessage: "hit i={i}"},
		{Line: 30},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sent breakpoints = %+v, want %+v", got, want)
	}

	// Verify omitted optional keys on plain breakpoint line 30.
	reqs := f.requests("setBreakpoints")
	if len(reqs) != 1 {
		t.Fatalf("expected 1 setBreakpoints request, got %d", len(reqs))
	}
	var rawArgs struct {
		Breakpoints []map[string]any `json:"breakpoints"`
	}
	if err := json.Unmarshal(reqs[0].Arguments, &rawArgs); err != nil {
		t.Fatalf("unmarshal setBreakpoints args: %v", err)
	}
	if len(rawArgs.Breakpoints) != 2 {
		t.Fatalf("raw breakpoints len = %d, want 2", len(rawArgs.Breakpoints))
	}
	for _, key := range []string{"condition", "hitCondition", "logMessage"} {
		if _, exists := rawArgs.Breakpoints[1][key]; exists {
			t.Fatalf("plain breakpoint unexpectedly included key %q: %+v", key, rawArgs.Breakpoints[1])
		}
	}

	// All disabled -> must transmit explicit empty array [], never null.
	if err := c.SetBreakpoints(ctx, filePath, []BreakpointSpec{
		{Line: 40, Enabled: boolPtr(false)},
	}); err != nil {
		t.Fatalf("SetBreakpoints(all disabled): %v", err)
	}
	reqs = f.requests("setBreakpoints")
	if !strings.Contains(string(reqs[1].Arguments), `"breakpoints":[]`) {
		t.Fatalf("expected explicit empty breakpoints array, got %s", string(reqs[1].Arguments))
	}
}

func TestSetBreakpointsMutedClearsAndRestores(t *testing.T) {
	updates := make(chan Snapshot, 16)
	c, f := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, func(s Snapshot) {
		updates <- s
	}, nil)
	defer func() { _ = c.Close() }()

	fileA := filepath.Join(c.rootDir, "a.go")
	fileB := filepath.Join(c.rootDir, "b.go")
	allBps := map[string][]BreakpointSpec{
		fileA: {
			{Line: 12, Condition: "x > 0"},
			{Line: 18, Enabled: boolPtr(false)},
		},
		fileB: {
			{Line: 25, HitCondition: "2", LogMessage: "reached b"},
		},
	}

	ctx := context.Background()
	if err := c.SetBreakpointsMuted(ctx, true, allBps); err != nil {
		t.Fatalf("SetBreakpointsMuted(true): %v", err)
	}
	if !c.Snapshot().BreakpointsMuted {
		t.Fatalf("expected Snapshot.BreakpointsMuted == true")
	}
	waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool { return s.BreakpointsMuted })

	if got := f.lastBreakpoints(fileA); len(got) != 0 {
		t.Fatalf("fileA breakpoints while muted = %+v, want empty", got)
	}
	if got := f.lastBreakpoints(fileB); len(got) != 0 {
		t.Fatalf("fileB breakpoints while muted = %+v, want empty", got)
	}

	// A direct SetBreakpoints call while muted must also send empty [].
	if err := c.SetBreakpoints(ctx, fileA, allBps[fileA]); err != nil {
		t.Fatalf("SetBreakpoints while muted: %v", err)
	}
	if got := f.lastBreakpoints(fileA); len(got) != 0 {
		t.Fatalf("fileA breakpoints after SetBreakpoints while muted = %+v, want empty", got)
	}

	// Unmuting restores all enabled breakpoints (still skipping disabled ones).
	if err := c.SetBreakpointsMuted(ctx, false, allBps); err != nil {
		t.Fatalf("SetBreakpointsMuted(false): %v", err)
	}
	if c.Snapshot().BreakpointsMuted {
		t.Fatalf("expected Snapshot.BreakpointsMuted == false")
	}
	waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool { return !s.BreakpointsMuted })

	wantA := []fakeSourceBreakpoint{{Line: 12, Condition: "x > 0"}}
	wantB := []fakeSourceBreakpoint{{Line: 25, HitCondition: "2", LogMessage: "reached b"}}
	if got := f.lastBreakpoints(fileA); !slices.Equal(got, wantA) {
		t.Fatalf("restored fileA breakpoints = %+v, want %+v", got, wantA)
	}
	if got := f.lastBreakpoints(fileB); !slices.Equal(got, wantB) {
		t.Fatalf("restored fileB breakpoints = %+v, want %+v", got, wantB)
	}
}

func TestSetExceptionBreakpointsStartupAndDynamic(t *testing.T) {
	t.Run("startup sends filters before configurationDone and respects initial cfg", func(t *testing.T) {
		cfg := LaunchConfig{
			Mode:             "debug",
			Program:          ".",
			BreakpointsMuted: true,
			ExceptionFilters: []string{"panic", "fatal"},
			Watches:          []string{"count", "user.Name"},
		}
		c, f := newFakeClient(t, cfg, false, nil, nil)
		defer func() { _ = c.Close() }()

		// Before handshake / configurationDone, initial cfg fields are already reflected.
		preSnap := c.Snapshot()
		if !preSnap.BreakpointsMuted {
			t.Fatalf("pre-handshake BreakpointsMuted = false, want true")
		}
		if !slices.Equal(preSnap.ExceptionFilters, []string{"panic", "fatal"}) {
			t.Fatalf("pre-handshake ExceptionFilters = %v", preSnap.ExceptionFilters)
		}
		if len(preSnap.Watches) != 2 || preSnap.Watches[0].Name != "count" || preSnap.Watches[1].Name != "user.Name" {
			t.Fatalf("pre-handshake Watches = %+v", preSnap.Watches)
		}

		filePath := filepath.Join(c.rootDir, "main.go")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := c.handshake(ctx, cfg, func() map[string][]BreakpointSpec {
			return map[string][]BreakpointSpec{
				filePath: {{Line: 15}},
			}
		}, nil)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}

		// Verify startup command order: setBreakpoints -> setExceptionBreakpoints -> configurationDone.
		cmds := f.allCommands()
		bpIdx := slices.Index(cmds, "setBreakpoints")
		excIdx := slices.Index(cmds, "setExceptionBreakpoints")
		cfgIdx := slices.Index(cmds, "configurationDone")
		if bpIdx < 0 || excIdx < 0 || cfgIdx < 0 {
			t.Fatalf("missing startup commands in %v", cmds)
		}
		if !(bpIdx < excIdx && excIdx < cfgIdx) {
			t.Fatalf("expected setBreakpoints < setExceptionBreakpoints < configurationDone, got %v", cmds)
		}
		if got := f.lastBreakpoints(filePath); len(got) != 0 {
			t.Fatalf("muted startup should send empty breakpoints, got %+v", got)
		}
		excCalls := f.allExceptionFilterCalls()
		if len(excCalls) != 1 || !slices.Equal(excCalls[0], []string{"panic", "fatal"}) {
			t.Fatalf("startup exception filters = %v, want [[panic fatal]]", excCalls)
		}
		if snap := c.Snapshot(); snap.State != "running" {
			t.Fatalf("post-handshake state = %q, want running", snap.State)
		}
	})

	t.Run("startup ignores non-fatal setExceptionBreakpoints error", func(t *testing.T) {
		cfg := LaunchConfig{
			Mode:             "debug",
			Program:          ".",
			ExceptionFilters: []string{"unsupported-filter"},
		}
		c, f := newFakeClient(t, cfg, false, nil, nil)
		defer func() { _ = c.Close() }()
		f.mu.Lock()
		f.exceptionFilterErr = "exception breakpoints unsupported"
		f.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.handshake(ctx, cfg, nil, nil); err != nil {
			t.Fatalf("handshake should succeed when setExceptionBreakpoints returns non-fatal error, got: %v", err)
		}
	})

	t.Run("dynamic updates and nil normalized to empty JSON array", func(t *testing.T) {
		updates := make(chan Snapshot, 16)
		c, f := newFakeClient(t, LaunchConfig{Mode: "debug", Program: "."}, false, func(s Snapshot) {
			updates <- s
		}, nil)
		defer func() { _ = c.Close() }()

		ctx := context.Background()
		if err := c.SetExceptionBreakpoints(ctx, []string{"unrecovered-panic"}); err != nil {
			t.Fatalf("SetExceptionBreakpoints: %v", err)
		}
		snap := waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
			return slices.Equal(s.ExceptionFilters, []string{"unrecovered-panic"})
		})
		// Mutating snapshot slice must not mutate client state.
		snap.ExceptionFilters[0] = "corrupted"
		if !slices.Equal(c.Snapshot().ExceptionFilters, []string{"unrecovered-panic"}) {
			t.Fatalf("Snapshot did not deep-copy ExceptionFilters")
		}

		// Passing nil must encode {"filters":[]} on the wire.
		if err := c.SetExceptionBreakpoints(ctx, nil); err != nil {
			t.Fatalf("SetExceptionBreakpoints(nil): %v", err)
		}
		waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
			return len(s.ExceptionFilters) == 0
		})
		reqs := f.requests("setExceptionBreakpoints")
		if len(reqs) != 2 {
			t.Fatalf("expected 2 setExceptionBreakpoints requests, got %d", len(reqs))
		}
		if !strings.Contains(string(reqs[1].Arguments), `"filters":[]`) {
			t.Fatalf("expected nil filters to marshal as {\"filters\":[]}, got %s", string(reqs[1].Arguments))
		}
	})
}

func TestWatchesConcurrentOrderedOnPauseAndSelectFrame(t *testing.T) {
	updates := make(chan Snapshot, 32)
	c, f := newFakeClient(t, LaunchConfig{
		Mode:    "debug",
		Program: ".",
		Watches: []string{" user ", "badExpr", "count"},
	}, false, func(s Snapshot) {
		updates <- s
	}, nil)
	defer func() { _ = c.Close() }()

	mainPath := filepath.Join(c.rootDir, "main.go")
	helperPath := filepath.Join(c.rootDir, "helper.go")

	// Set up 2 frames and expandable struct children for ref 500.
	type evalPending struct {
		req  dapMessage
		call fakeEvalCall
	}
	var (
		barrierMu sync.Mutex
		batch     []evalPending
		useGate   = true
	)
	replyWatch := func(req dapMessage, call fakeEvalCall) {
		if call.Context != "watch" {
			t.Errorf("watch evaluate context = %q, want watch", call.Context)
		}
		switch call.Expression {
		case "user":
			if call.FrameID == 101 {
				f.reply(req, true, map[string]any{
					"result":             `User{Name: "alice"}`,
					"type":               "User",
					"variablesReference": 500,
				})
			} else {
				f.reply(req, true, map[string]any{
					"result":             `User{Name: "bob"}`,
					"type":               "User",
					"variablesReference": 501,
				})
			}
		case "badExpr":
			f.replyError(req, "undefined: badExpr")
		case "count":
			val := "10"
			if call.FrameID == 102 {
				val = "99"
			}
			f.reply(req, true, map[string]any{
				"result":             val,
				"type":               "int",
				"variablesReference": 0,
			})
		default:
			f.replyError(req, "unexpected expr: "+call.Expression)
		}
	}

	f.mu.Lock()
	f.threads = []Goroutine{{ID: 1, Name: "main"}}
	f.frames = []fakeFrame{
		{ID: 101, Name: "main.main", Path: mainPath, Line: 12, Column: 1},
		{ID: 102, Name: "main.helper", Path: helperPath, Line: 34, Column: 1},
	}
	f.scopesByFrame = map[int][]fakeScope{
		101: {{Name: "Locals", VariablesReference: 1001}},
		102: {{Name: "Locals", VariablesReference: 1002}},
	}
	f.varsByRef = map[int][]fakeVariable{
		1001: {{Name: "count", Value: "10", Type: "int"}},
		1002: {{Name: "count", Value: "99", Type: "int"}},
		500:  {{Name: "Name", Value: `"alice"`, Type: "string", EvaluateName: "user.Name"}},
	}
	// Hold all 3 watch evaluate requests until all 3 arrive concurrently, then reply in reverse order!
	f.onEvaluate = func(f *fakeDAP, req dapMessage, call fakeEvalCall) {
		barrierMu.Lock()
		gated := useGate
		if !gated {
			barrierMu.Unlock()
			go replyWatch(req, call)
			return
		}
		batch = append(batch, evalPending{req: req, call: call})
		if len(batch) < 3 {
			barrierMu.Unlock()
			return
		}
		ready := batch
		batch = nil
		useGate = false
		barrierMu.Unlock()
		// Reply in reverse order to prove evaluateWatches preserves input slice order.
		go func() {
			for i := len(ready) - 1; i >= 0; i-- {
				replyWatch(ready[i].req, ready[i].call)
			}
		}()
	}
	f.mu.Unlock()

	// Trigger pause -> refreshPausedState evaluates all 3 watches concurrently.
	f.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
	snap := waitForSnapshot(t, updates, 3*time.Second, func(s Snapshot) bool {
		return s.State == "paused" && len(s.Watches) == 3
	})

	if snap.ActiveFrameID != 101 {
		t.Fatalf("ActiveFrameID = %d, want 101", snap.ActiveFrameID)
	}
	wantWatches := []Variable{
		{Name: "user", Value: `User{Name: "alice"}`, Type: "User", EvaluateName: "user", Ref: 500},
		{Name: "badExpr", Value: "<error: undefined: badExpr>", Type: "error", EvaluateName: "badExpr"},
		{Name: "count", Value: "10", Type: "int", EvaluateName: "count"},
	}
	if !slices.Equal(snap.Watches, wantWatches) {
		t.Fatalf("Watches on pause = %+v, want %+v", snap.Watches, wantWatches)
	}

	// Snapshot must deep-copy Watches.
	snap.Watches[0].Value = "mutated"
	if c.Snapshot().Watches[0].Value != `User{Name: "alice"}` {
		t.Fatalf("Snapshot did not deep-copy Watches")
	}

	// Expand nested struct from watch VariablesReference -> children carry ParentRef == 500.
	ctx := context.Background()
	children, err := c.ExpandVariable(ctx, snap.Watches[0].Ref)
	if err != nil {
		t.Fatalf("ExpandVariable(500): %v", err)
	}
	if len(children) != 1 || children[0].Name != "Name" || children[0].ParentRef != 500 {
		t.Fatalf("expanded watch children = %+v, want Name with ParentRef=500", children)
	}

	// SelectFrame(102) re-evaluates watches against frame 102.
	if err := c.SelectFrame(ctx, 102); err != nil {
		t.Fatalf("SelectFrame(102): %v", err)
	}
	snap = waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return s.ActiveFrameID == 102 && len(s.Watches) == 3 && s.Watches[2].Value == "99"
	})
	if snap.Watches[0].Value != `User{Name: "bob"}` || snap.Watches[0].Ref != 501 {
		t.Fatalf("frame 102 watch[0] = %+v", snap.Watches[0])
	}
	if snap.Watches[1].Type != "error" || snap.Watches[1].Value != "<error: undefined: badExpr>" {
		t.Fatalf("frame 102 watch[1] = %+v", snap.Watches[1])
	}

	// SetWatches while paused immediately evaluates and notifies onChange.
	if err := c.SetWatches(ctx, []string{"  count  ", ""}); err != nil {
		t.Fatalf("SetWatches(paused): %v", err)
	}
	snap = waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return len(s.Watches) == 1 && s.Watches[0].Name == "count" && s.Watches[0].Value == "99"
	})
	if len(snap.Watches) != 1 {
		t.Fatalf("expected 1 watch, got %+v", snap.Watches)
	}

	// Clearing watches while paused sets Snapshot.Watches to nil.
	if err := c.SetWatches(ctx, nil); err != nil {
		t.Fatalf("SetWatches(nil): %v", err)
	}
	snap = waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return s.Watches == nil
	})

	// Resume -> ActiveFrameID cleared, SetWatches while running does not call evaluate.
	if err := c.Continue(ctx); err != nil {
		t.Fatalf("Continue: %v", err)
	}
	waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return s.State == "running" && s.ActiveFrameID == 0
	})
	evalsBefore := len(f.allEvalCalls())
	if err := c.SetWatches(ctx, []string{"count"}); err != nil {
		t.Fatalf("SetWatches(running): %v", err)
	}
	snap = waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return len(s.Watches) == 1 && s.Watches[0].Name == "count" && s.Watches[0].Value == ""
	})
	if len(f.allEvalCalls()) != evalsBefore {
		t.Fatalf("SetWatches while running must not issue evaluate requests")
	}
	if err := c.SetWatches(ctx, []string{}); err != nil {
		t.Fatalf("SetWatches(empty while running): %v", err)
	}
	waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return s.Watches == nil
	})
}

func TestStalePausedWatchRefreshDiscardedOnResume(t *testing.T) {
	evalStarted := make(chan struct{}, 1)
	releaseEval := make(chan struct{})
	c, f := newFakeClient(t, LaunchConfig{
		Mode:    "debug",
		Program: ".",
		Watches: []string{"x"},
	}, false, nil, nil)
	defer func() { _ = c.Close() }()

	f.mu.Lock()
	f.threads = []Goroutine{{ID: 1, Name: "main"}}
	f.frames = []fakeFrame{{ID: 101, Name: "main.main", Path: filepath.Join(c.rootDir, "main.go"), Line: 5}}
	f.scopesByFrame = map[int][]fakeScope{101: {{Name: "Locals", VariablesReference: 1001}}}
	f.varsByRef = map[int][]fakeVariable{1001: {{Name: "x", Value: "1", Type: "int"}}}
	f.onEvaluate = func(f *fakeDAP, req dapMessage, call fakeEvalCall) {
		select {
		case evalStarted <- struct{}{}:
		default:
		}
		go func() {
			<-releaseEval
			f.reply(req, true, map[string]any{"result": "1", "type": "int"})
		}()
	}
	f.mu.Unlock()

	refreshed := make(chan struct{})
	go func() {
		c.refreshPausedState(1, "breakpoint")
		close(refreshed)
	}()

	select {
	case <-evalStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for watch evaluate to start")
	}

	// Resume execution while refreshPausedState is blocked evaluating watches.
	if err := c.Continue(context.Background()); err != nil {
		t.Fatalf("Continue: %v", err)
	}
	close(releaseEval)

	select {
	case <-refreshed:
	case <-time.After(2 * time.Second):
		t.Fatalf("refreshPausedState did not finish")
	}

	snap := c.Snapshot()
	if snap.State != "running" {
		t.Fatalf("stale paused refresh overwrote state: got %q, want running", snap.State)
	}
	if len(snap.Watches) != 1 || snap.Watches[0].Value != "" {
		t.Fatalf("stale watch evaluation must not commit after resume: got %+v", snap.Watches)
	}
}

func TestSetVariableMutatesPopulatesParentRefAndRefreshesSnapshot(t *testing.T) {
	updates := make(chan Snapshot, 32)
	c, f := newFakeClient(t, LaunchConfig{
		Mode:    "debug",
		Program: ".",
		Watches: []string{"x * 2"},
	}, false, func(s Snapshot) {
		updates <- s
	}, nil)
	defer func() { _ = c.Close() }()

	f.mu.Lock()
	f.threads = []Goroutine{{ID: 1, Name: "main"}}
	f.frames = []fakeFrame{{ID: 201, Name: "main.main", Path: filepath.Join(c.rootDir, "main.go"), Line: 20}}
	f.scopesByFrame = map[int][]fakeScope{
		201: {
			{Name: "Locals", VariablesReference: 1001},
			{Name: "Globals", VariablesReference: 9999},
		},
	}
	f.varsByRef = map[int][]fakeVariable{
		1001: {
			{Name: "x", Value: "41", Type: "int", EvaluateName: "x", VariablesReference: 0},
			{Name: "cfg", Value: "Config{Port: 8080}", Type: "Config", EvaluateName: "cfg", VariablesReference: 2001},
		},
		2001: {
			{Name: "Port", Value: "8080", Type: "int", EvaluateName: "cfg.Port", VariablesReference: 0},
		},
	}
	// Evaluate "x * 2" dynamically against the live variable store in f.varsByRef[1001].
	f.onEvaluate = func(f *fakeDAP, req dapMessage, call fakeEvalCall) {
		if call.Expression != "x * 2" {
			f.replyError(req, "unexpected expression: "+call.Expression)
			return
		}
		f.mu.Lock()
		var xVal string
		for _, v := range f.varsByRef[1001] {
			if v.Name == "x" {
				xVal = v.Value
				break
			}
		}
		f.mu.Unlock()
		n, err := strconv.Atoi(xVal)
		if err != nil {
			f.replyError(req, "bad int: "+xVal)
			return
		}
		f.reply(req, true, map[string]any{
			"result":             strconv.Itoa(n * 2),
			"type":               "int",
			"variablesReference": 0,
		})
	}
	f.mu.Unlock()

	f.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
	snap := waitForSnapshot(t, updates, 3*time.Second, func(s Snapshot) bool {
		return s.State == "paused" && len(s.Variables) == 2 && len(s.Watches) == 1
	})

	// Every scope variable has ParentRef == scope's VariablesReference (1001).
	for _, v := range snap.Variables {
		if v.ParentRef != 1001 {
			t.Fatalf("variable %q ParentRef = %d, want 1001", v.Name, v.ParentRef)
		}
	}
	if snap.Watches[0].Value != "82" {
		t.Fatalf("initial watch x * 2 = %q, want 82", snap.Watches[0].Value)
	}

	ctx := context.Background()
	// Validation checks: no DAP setVariable request should be sent for invalid args.
	if _, err := c.SetVariable(ctx, 0, "x", "100"); err == nil {
		t.Fatalf("expected error for parentRef == 0")
	}
	if _, err := c.SetVariable(ctx, 1001, "", "100"); err == nil {
		t.Fatalf("expected error for empty name")
	}
	if calls := f.allSetVarCalls(); len(calls) != 0 {
		t.Fatalf("invalid SetVariable calls should not send requests, got %+v", calls)
	}

	// Mutate top-level local variable x -> 100.
	updated, err := c.SetVariable(ctx, 1001, "x", "100")
	if err != nil {
		t.Fatalf("SetVariable(x=100): %v", err)
	}
	wantVar := Variable{Name: "x", Value: "100", Type: "int", Ref: 0, ParentRef: 1001}
	if updated != wantVar {
		t.Fatalf("SetVariable returned %+v, want %+v", updated, wantVar)
	}

	// Snapshot.Variables and Snapshot.Watches must immediately reflect the mutation and notify onChange.
	snap = waitForSnapshot(t, updates, 2*time.Second, func(s Snapshot) bool {
		return len(s.Variables) > 0 && s.Variables[0].Value == "100" && len(s.Watches) == 1 && s.Watches[0].Value == "200"
	})
	if snap.Variables[0].ParentRef != 1001 {
		t.Fatalf("refreshed variable x ParentRef = %d, want 1001", snap.Variables[0].ParentRef)
	}

	// Expand nested struct -> child carries ParentRef == 2001, then mutate nested field Port -> 9090.
	children, err := c.ExpandVariable(ctx, 2001)
	if err != nil {
		t.Fatalf("ExpandVariable(2001): %v", err)
	}
	if len(children) != 1 || children[0].Name != "Port" || children[0].ParentRef != 2001 || children[0].Value != "8080" {
		t.Fatalf("children before mutation = %+v", children)
	}

	updatedPort, err := c.SetVariable(ctx, children[0].ParentRef, children[0].Name, "9090")
	if err != nil {
		t.Fatalf("SetVariable(Port=9090): %v", err)
	}
	if updatedPort != (Variable{Name: "Port", Value: "9090", Type: "int", Ref: 0, ParentRef: 2001}) {
		t.Fatalf("SetVariable(Port) = %+v", updatedPort)
	}
	childrenAfter, err := c.ExpandVariable(ctx, 2001)
	if err != nil {
		t.Fatalf("ExpandVariable(2001) after mutation: %v", err)
	}
	if len(childrenAfter) != 1 || childrenAfter[0].Value != "9090" || childrenAfter[0].ParentRef != 2001 {
		t.Fatalf("children after mutation = %+v", childrenAfter)
	}

	// Verify wire setVariable requests.
	wantCalls := []fakeSetVarCall{
		{VariablesReference: 1001, Name: "x", Value: "100"},
		{VariablesReference: 2001, Name: "Port", Value: "9090"},
	}
	if gotCalls := f.allSetVarCalls(); !slices.Equal(gotCalls, wantCalls) {
		t.Fatalf("setVariable calls = %+v, want %+v", gotCalls, wantCalls)
	}

	// Error response from DAP setVariable is returned cleanly.
	if _, err := c.SetVariable(ctx, 1001, "nonexistent", "1"); err == nil {
		t.Fatalf("expected error for unknown variable")
	}
}
