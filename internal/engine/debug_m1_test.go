package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/lsp"
)

func boolPtr(v bool) *bool { return &v }

func newM1TestEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	ws := t.TempDir()
	for rel, content := range map[string]string{
		"main.go":       "package main\n\nfunc main() {}\n",
		"pkg/worker.go": "package pkg\n\nfunc Work() {}\n",
	} {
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

func TestBreakpointIsEnabledAndUpdateSpec(t *testing.T) {
	if !(Breakpoint{}).IsEnabled() {
		t.Fatalf("nil Enabled should default to true")
	}
	if !(Breakpoint{Enabled: boolPtr(true)}).IsEnabled() {
		t.Fatalf("&true should be enabled")
	}
	if (Breakpoint{Enabled: boolPtr(false)}).IsEnabled() {
		t.Fatalf("&false should be disabled")
	}

	eng, ws := newM1TestEngine(t)
	ctx := context.Background()
	mainPath := filepath.Join(ws, "main.go")

	added, err := eng.ToggleBreakpoint(ctx, mainPath, 3, "", "user")
	if err != nil || !added {
		t.Fatalf("ToggleBreakpoint: added=%v err=%v", added, err)
	}

	// Update with explicit enabled=false + condition/hit/log (with whitespace trimmed).
	if err := eng.UpdateBreakpointSpec(mainPath, 3, boolPtr(false), " x > 1 ", " == 3 ", " hit {x} "); err != nil {
		t.Fatalf("UpdateBreakpointSpec: %v", err)
	}
	bps := eng.BreakpointsForFile(mainPath)
	if len(bps) != 1 {
		t.Fatalf("len(bps) = %d, want 1", len(bps))
	}
	bp := bps[0]
	if bp.IsEnabled() || bp.Enabled == nil || *bp.Enabled {
		t.Fatalf("expected disabled breakpoint, got %+v", bp)
	}
	if bp.Condition != "x > 1" || bp.HitCondition != "== 3" || bp.LogMessage != "hit {x}" {
		t.Fatalf("unexpected updated fields: %+v", bp)
	}

	// Updating with enabled=nil must preserve existing disabled state while updating expressions.
	if err := eng.UpdateBreakpointSpec(mainPath, 3, nil, "x > 2", "5", "log {y}"); err != nil {
		t.Fatalf("UpdateBreakpointSpec(enabled=nil): %v", err)
	}
	bps = eng.BreakpointsForFile(mainPath)
	if bps[0].IsEnabled() {
		t.Fatalf("UpdateBreakpointSpec with nil enabled should preserve disabled state")
	}
	if bps[0].Condition != "x > 2" || bps[0].HitCondition != "5" || bps[0].LogMessage != "log {y}" {
		t.Fatalf("unexpected updated fields after nil enabled: %+v", bps[0])
	}

	// Snapshot must carry Enabled, Condition, HitCondition, LogMessage.
	snapMap := eng.snapshotBreakpointsByFile()
	specs := snapMap[filepath.Clean(mainPath)]
	if len(specs) != 1 || specs[0].IsEnabled() || specs[0].Condition != "x > 2" ||
		specs[0].HitCondition != "5" || specs[0].LogMessage != "log {y}" {
		t.Fatalf("snapshotBreakpointsByFile mismatch: %+v", specs)
	}

	// Nonexistent breakpoint returns error.
	if err := eng.UpdateBreakpointSpec(mainPath, 99, boolPtr(true), "", "", ""); err == nil {
		t.Fatalf("expected error updating nonexistent breakpoint")
	}
}

func TestToggleBreakpointEnabled(t *testing.T) {
	eng, ws := newM1TestEngine(t)
	ctx := context.Background()
	mainPath := filepath.Join(ws, "main.go")

	if _, err := eng.ToggleBreakpoint(ctx, mainPath, 3, "i == 1", "user"); err != nil {
		t.Fatal(err)
	}

	// Default is enabled -> first toggle disables it.
	next, err := eng.ToggleBreakpointEnabled(mainPath, 3)
	if err != nil || next {
		t.Fatalf("first ToggleBreakpointEnabled = (%v, %v), want (false, nil)", next, err)
	}
	if eng.BreakpointsForFile(mainPath)[0].IsEnabled() {
		t.Fatalf("expected breakpoint to be disabled")
	}

	// Second toggle re-enables it.
	next, err = eng.ToggleBreakpointEnabled(mainPath, 3)
	if err != nil || !next {
		t.Fatalf("second ToggleBreakpointEnabled = (%v, %v), want (true, nil)", next, err)
	}
	if !eng.BreakpointsForFile(mainPath)[0].IsEnabled() {
		t.Fatalf("expected breakpoint to be enabled")
	}

	// Nonexistent breakpoint returns error.
	if _, err := eng.ToggleBreakpointEnabled(mainPath, 42); err == nil {
		t.Fatalf("expected error toggling nonexistent breakpoint")
	}
}

func TestBreakpointSpecsEqualDistinctBoolPointers(t *testing.T) {
	aTrue := []dap.BreakpointSpec{{Line: 10, Enabled: boolPtr(true), Condition: "x>0", HitCondition: "2", LogMessage: "hi"}}
	bTrue := []dap.BreakpointSpec{{Line: 10, Enabled: boolPtr(true), Condition: "x>0", HitCondition: "2", LogMessage: "hi"}}
	nilEnabled := []dap.BreakpointSpec{{Line: 10, Enabled: nil, Condition: "x>0", HitCondition: "2", LogMessage: "hi"}}
	aFalse := []dap.BreakpointSpec{{Line: 10, Enabled: boolPtr(false), Condition: "x>0", HitCondition: "2", LogMessage: "hi"}}
	bFalse := []dap.BreakpointSpec{{Line: 10, Enabled: boolPtr(false), Condition: "x>0", HitCondition: "2", LogMessage: "hi"}}
	diffHit := []dap.BreakpointSpec{{Line: 10, Enabled: boolPtr(true), Condition: "x>0", HitCondition: "3", LogMessage: "hi"}}
	diffLog := []dap.BreakpointSpec{{Line: 10, Enabled: boolPtr(true), Condition: "x>0", HitCondition: "2", LogMessage: "bye"}}

	if !breakpointSpecsEqual(aTrue, bTrue) {
		t.Fatalf("distinct &true pointers with identical fields must compare equal")
	}
	if !breakpointSpecsEqual(aTrue, nilEnabled) {
		t.Fatalf("&true and nil Enabled must compare equal")
	}
	if !breakpointSpecsEqual(aFalse, bFalse) {
		t.Fatalf("distinct &false pointers with identical fields must compare equal")
	}
	if breakpointSpecsEqual(aTrue, aFalse) {
		t.Fatalf("&true and &false must NOT compare equal")
	}
	if breakpointSpecsEqual(nilEnabled, aFalse) {
		t.Fatalf("nil and &false must NOT compare equal")
	}
	if breakpointSpecsEqual(aTrue, diffHit) {
		t.Fatalf("different HitCondition must NOT compare equal")
	}
	if breakpointSpecsEqual(aTrue, diffLog) {
		t.Fatalf("different LogMessage must NOT compare equal")
	}

	// Verify changedBreakpointFiles uses value equality across distinct *bool pointers.
	if got := changedBreakpointFiles(
		map[string][]dap.BreakpointSpec{"/a.go": aTrue},
		map[string][]dap.BreakpointSpec{"/a.go": bTrue},
	); len(got) != 0 {
		t.Fatalf("expected no changed files for equal specs with distinct *bool pointers, got %v", got)
	}
	if got := changedBreakpointFiles(
		map[string][]dap.BreakpointSpec{"/a.go": aTrue},
		map[string][]dap.BreakpointSpec{"/a.go": aFalse},
	); !slices.Equal(got, []string{"/a.go"}) {
		t.Fatalf("expected /a.go changed when Enabled flipped, got %v", got)
	}
}

func TestRestoreDebugSessionAndExportSavedBreakpoints(t *testing.T) {
	eng, ws := newM1TestEngine(t)
	ctx := context.Background()

	saved := []config.SavedBreakpoint{
		{Path: "main.go", Line: 3, Enabled: boolPtr(true), Condition: "i > 1", HitCondition: "== 2", Source: "user"},
		{Path: "pkg/worker.go", Line: 2, Enabled: boolPtr(false), LogMessage: "worker {id}", Source: "ai"},
		{Path: "pkg/worker.go", Line: 3}, // nil Enabled, empty Source -> defaults to enabled & "user"
		{Path: "", Line: 10},             // invalid, skipped
		{Path: "main.go", Line: 0},       // invalid, skipped
	}
	eng.RestoreDebugSession(saved, true, []string{" panic ", "", "panic", "unhandled"}, []string{" len(items) ", "len(items)", "", "err"})

	if !eng.BreakpointsMuted() {
		t.Fatalf("expected BreakpointsMuted=true after RestoreDebugSession")
	}
	if got := eng.ExceptionBreakFilters(); !slices.Equal(got, []string{"panic", "unhandled"}) {
		t.Fatalf("ExceptionBreakFilters = %v, want [panic unhandled]", got)
	}
	watches, err := eng.DebugWatches(ctx)
	if err != nil || !slices.Equal(watches, []string{"len(items)", "err"}) {
		t.Fatalf("DebugWatches = (%v, %v), want ([len(items) err], nil)", watches, err)
	}

	// Idle DebugState should reflect muted, exception filters, and watches.
	snap, err := eng.DebugState(ctx)
	if err != nil {
		t.Fatalf("DebugState: %v", err)
	}
	if snap.State != "idle" || !snap.BreakpointsMuted || !slices.Equal(snap.ExceptionFilters, []string{"panic", "unhandled"}) {
		t.Fatalf("unexpected idle DebugState: %+v", snap)
	}
	if len(snap.Watches) != 2 || snap.Watches[0].Name != "len(items)" || snap.Watches[1].Name != "err" {
		t.Fatalf("unexpected idle DebugState watches: %+v", snap.Watches)
	}

	exported := eng.ExportSavedBreakpoints()
	if len(exported) != 3 {
		t.Fatalf("len(exported) = %d, want 3: %+v", len(exported), exported)
	}
	if exported[0].Path != "main.go" || exported[0].Line != 3 || exported[0].Enabled == nil || !*exported[0].Enabled ||
		exported[0].Condition != "i > 1" || exported[0].HitCondition != "== 2" || exported[0].Source != "user" {
		t.Fatalf("exported[0] mismatch: %+v", exported[0])
	}
	if exported[1].Path != "pkg/worker.go" || exported[1].Line != 2 || exported[1].Enabled == nil || *exported[1].Enabled ||
		exported[1].LogMessage != "worker {id}" || exported[1].Source != "ai" {
		t.Fatalf("exported[1] mismatch: %+v", exported[1])
	}
	if exported[2].Path != "pkg/worker.go" || exported[2].Line != 3 || exported[2].Enabled != nil || exported[2].Source != "user" {
		t.Fatalf("exported[2] mismatch: %+v", exported[2])
	}

	// Round-trip into a fresh Engine on the same workspace.
	eng2, err := New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	eng2.RestoreDebugSession(exported, eng.BreakpointsMuted(), eng.ExceptionBreakFilters(), watches)
	bps2, err := eng2.ListBreakpoints(ctx)
	if err != nil || len(bps2) != 3 {
		t.Fatalf("round-tripped breakpoints = (%+v, %v)", bps2, err)
	}
	if !bps2[0].IsEnabled() || bps2[1].IsEnabled() || !bps2[2].IsEnabled() {
		t.Fatalf("round-tripped enabled states mismatch: %+v", bps2)
	}
}

func TestDebugWatchesCRUD(t *testing.T) {
	eng, _ := newM1TestEngine(t)
	ctx := context.Background()

	// AddDebugWatch rejects empty.
	if _, err := eng.AddDebugWatch(ctx, "   "); err == nil {
		t.Fatalf("expected error adding empty watch")
	}

	// Add watches with whitespace and duplicate.
	if _, err := eng.AddDebugWatch(ctx, "  len(xs) "); err != nil {
		t.Fatalf("AddDebugWatch 1: %v", err)
	}
	if _, err := eng.AddDebugWatch(ctx, "err"); err != nil {
		t.Fatalf("AddDebugWatch 2: %v", err)
	}
	if _, err := eng.AddDebugWatch(ctx, "len(xs)"); err != nil {
		t.Fatalf("AddDebugWatch dup: %v", err)
	}
	got, _ := eng.DebugWatches(ctx)
	if !slices.Equal(got, []string{"len(xs)", "err"}) {
		t.Fatalf("after Add: %v, want [len(xs) err]", got)
	}

	// UpdateDebugWatch in-place + out-of-range + empty guards.
	if _, err := eng.UpdateDebugWatch(ctx, 1, " fmt.Sprint(err) "); err != nil {
		t.Fatalf("UpdateDebugWatch: %v", err)
	}
	if _, err := eng.UpdateDebugWatch(ctx, 5, "x"); err == nil {
		t.Fatalf("expected out-of-range error on UpdateDebugWatch")
	}
	if _, err := eng.UpdateDebugWatch(ctx, 0, "  "); err == nil {
		t.Fatalf("expected empty expression error on UpdateDebugWatch")
	}
	got, _ = eng.DebugWatches(ctx)
	if !slices.Equal(got, []string{"len(xs)", "fmt.Sprint(err)"}) {
		t.Fatalf("after Update: %v, want [len(xs) fmt.Sprint(err)]", got)
	}

	// RemoveDebugWatch + out-of-range guard.
	if _, err := eng.RemoveDebugWatch(ctx, -1); err == nil {
		t.Fatalf("expected error removing negative index")
	}
	snap, err := eng.RemoveDebugWatch(ctx, 0)
	if err != nil {
		t.Fatalf("RemoveDebugWatch(0): %v", err)
	}
	got, _ = eng.DebugWatches(ctx)
	if !slices.Equal(got, []string{"fmt.Sprint(err)"}) {
		t.Fatalf("after Remove(0): %v", got)
	}
	if len(snap.Watches) != 1 || snap.Watches[0].Name != "fmt.Sprint(err)" {
		t.Fatalf("snapshot watches after Remove(0): %+v", snap.Watches)
	}

	// DebugSetWatches replaces entire list.
	snap, err = eng.DebugSetWatches(ctx, []string{" a ", "b", "a", ""})
	if err != nil {
		t.Fatalf("DebugSetWatches: %v", err)
	}
	got, _ = eng.DebugWatches(ctx)
	if !slices.Equal(got, []string{"a", "b"}) || len(snap.Watches) != 2 {
		t.Fatalf("after DebugSetWatches: list=%v snap=%+v", got, snap.Watches)
	}
}

func TestSetBreakpointsMutedAndExceptionFilters(t *testing.T) {
	eng, _ := newM1TestEngine(t)
	ctx := context.Background()

	var changes atomic.Int32
	eng.SetHooks(func() { changes.Add(1) }, nil)

	snap, err := eng.DebugSetBreakpointsMuted(ctx, true)
	if err != nil {
		t.Fatalf("DebugSetBreakpointsMuted(true): %v", err)
	}
	if !eng.BreakpointsMuted() || !snap.BreakpointsMuted {
		t.Fatalf("expected muted=true, engine=%v snap=%v", eng.BreakpointsMuted(), snap.BreakpointsMuted)
	}

	if err := eng.SetBreakpointsMuted(ctx, false); err != nil {
		t.Fatalf("SetBreakpointsMuted(false): %v", err)
	}
	if eng.BreakpointsMuted() {
		t.Fatalf("expected muted=false")
	}

	snap, err = eng.DebugSetExceptionFilters(ctx, []string{" panic ", "", "panic"})
	if err != nil {
		t.Fatalf("DebugSetExceptionFilters: %v", err)
	}
	if !slices.Equal(eng.ExceptionBreakFilters(), []string{"panic"}) || !slices.Equal(snap.ExceptionFilters, []string{"panic"}) {
		t.Fatalf("unexpected exception filters: engine=%v snap=%v", eng.ExceptionBreakFilters(), snap.ExceptionFilters)
	}

	if err := eng.SetExceptionBreakFilters(ctx, nil); err != nil {
		t.Fatalf("SetExceptionBreakFilters(nil): %v", err)
	}
	if len(eng.ExceptionBreakFilters()) != 0 {
		t.Fatalf("expected empty exception filters, got %v", eng.ExceptionBreakFilters())
	}
	if changes.Load() < 4 {
		t.Fatalf("expected onChange notifications, got %d", changes.Load())
	}

	// DebugSetVariable without active session must fail cleanly.
	if _, err := eng.DebugSetVariable(ctx, 1, "x", "42"); err == nil {
		t.Fatalf("expected error calling DebugSetVariable with no active session")
	}
}

func TestSameServerConfigGoplsStaticcheckAndCompositeLiteralTypes(t *testing.T) {
	base := lsp.GoplsConfig()
	if !sameServerConfig(base, lsp.GoplsConfig()) {
		t.Fatalf("identical GoplsConfig must compare equal")
	}

	withStaticcheck := base
	withStaticcheck.GoplsStaticcheck = true
	if sameServerConfig(base, withStaticcheck) {
		t.Fatalf("sameServerConfig must detect GoplsStaticcheck change")
	}

	withCompLit := base
	withCompLit.GoplsCompositeLiteralTypes = true
	if sameServerConfig(base, withCompLit) {
		t.Fatalf("sameServerConfig must detect GoplsCompositeLiteralTypes change")
	}

	bothA := base
	bothA.GoplsStaticcheck = true
	bothA.GoplsCompositeLiteralTypes = true
	bothB := bothA
	if !sameServerConfig(bothA, bothB) {
		t.Fatalf("identical GoplsStaticcheck+GoplsCompositeLiteralTypes must compare equal")
	}

	emptyEnv := base
	emptyEnv.Env = map[string]string{}
	if !sameServerConfig(base, emptyEnv) {
		t.Fatalf("nil and empty Env maps must compare equal")
	}

	withEnv := base
	withEnv.Env = map[string]string{"GOROOT": "/opt/go1.24", "GOPROXY": "https://goproxy.cn,direct"}
	if sameServerConfig(base, withEnv) {
		t.Fatalf("sameServerConfig must detect Env addition")
	}
	withEnvChanged := base
	withEnvChanged.Env = map[string]string{"GOROOT": "/opt/go1.25", "GOPROXY": "https://goproxy.cn,direct"}
	if sameServerConfig(withEnv, withEnvChanged) {
		t.Fatalf("sameServerConfig must detect Env value change")
	}
	withEnvSame := base
	withEnvSame.Env = map[string]string{"GOPROXY": "https://goproxy.cn,direct", "GOROOT": "/opt/go1.24"}
	if !sameServerConfig(withEnv, withEnvSame) {
		t.Fatalf("identical Env maps must compare equal")
	}
}
