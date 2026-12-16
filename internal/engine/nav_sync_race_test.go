package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

func waitForLogOccurrences(t *testing.T, logPath, needle string, wantMin int) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(logPath); err == nil {
			last = string(raw)
			if strings.Count(last, needle) >= wantMin {
				return last
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d occurrences of %q in %s; got %d:\n%s",
		wantMin, needle, logPath, strings.Count(last, needle), last)
	return last
}

func TestLargeFileThresholdCrossDetachesLSP(t *testing.T) {
	ws := t.TempDir()
	logPath := filepath.Join(ws, "threshold-lsp.log")
	filePath := filepath.Join(ws, "grow.go")
	smallSrc := "package demo\n\nfunc Hello() {}\n"
	if err := os.WriteFile(filePath, []byte(smallSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODE_LIFECYCLE_LSP_LOG", logPath)

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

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

	doc, err := eng.GetOrOpenDocument(filePath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	uri := lsp.PathToURI(filepath.Clean(filePath))
	waitForLogOccurrences(t, logPath, "textDocument/didOpen "+uri, 1)

	if doc.IsLargeFile() {
		t.Fatalf("expected initial small doc to have LargeFile=false")
	}
	if !doc.hasLSPClient() {
		t.Fatalf("expected small doc to attach to active LSP client")
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncNormal {
		t.Fatalf("initial docLSPSyncState = %v, want lspSyncNormal", st)
	}

	// 1. Grow buffer above MaxLSPFileBytes -> SyncDocument must set LargeFile=true,
	// clear lspClient/version/lastSyncedVer, and send textDocument/didClose.
	largeSrc := "package demo\n\nfunc BigTarget() {}\n" + strings.Repeat("// pad\n", (MaxLSPFileBytes/7)+64)
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: largeSrc})
	eng.SyncDocument(doc)

	if !doc.IsLargeFile() {
		t.Fatalf("expected LargeFile=true after growing past MaxLSPFileBytes")
	}
	if doc.hasLSPClient() {
		t.Fatalf("expected lspClient cleared after crossing MaxLSPFileBytes")
	}
	doc.mu.Lock()
	lspVer, lastVer := doc.lspVersion, doc.lastSyncedVer
	doc.mu.Unlock()
	if lspVer != 0 || lastVer != 0 {
		t.Fatalf("expected lspVersion=0 and lastSyncedVer=0 after detach, got (%d, %d)", lspVer, lastVer)
	}
	waitForLogOccurrences(t, logPath, "textDocument/didClose "+uri, 1)

	if st := eng.docLSPSyncState(doc); st != lspSyncUnsyncedLarge {
		t.Fatalf("modified large docLSPSyncState = %v, want lspSyncUnsyncedLarge", st)
	}

	// 2. Save large file -> diskSize/diskModNano recorded, clean on disk -> lspSyncCleanLargeOnDisk,
	// and LSP immediately notified via workspace/didChangeWatchedFiles.
	if err := eng.SaveFile(ctx, filePath); err != nil {
		t.Fatalf("SaveFile(large): %v", err)
	}
	waitForLogOccurrences(t, logPath, "workspace/didChangeWatchedFiles", 1)
	if !doc.IsLargeFile() || doc.Buffer.Modified() || doc.hasLSPClient() {
		t.Fatalf("after large save: LargeFile=%v Modified=%v hasLSPClient=%v", doc.IsLargeFile(), doc.Buffer.Modified(), doc.hasLSPClient())
	}
	diskSize, diskMod := doc.diskMeta()
	if diskSize != int64(len(largeSrc)) || diskMod == 0 {
		t.Fatalf("expected recorded diskMeta=(%d, non-zero), got (%d, %d)", len(largeSrc), diskSize, diskMod)
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncCleanLargeOnDisk {
		t.Fatalf("saved large docLSPSyncState = %v, want lspSyncCleanLargeOnDisk", st)
	}

	// External disk divergence must immediately downgrade state back to lspSyncUnsyncedLarge.
	extSrc := largeSrc + "// external change\n"
	if err := os.WriteFile(filePath, []byte(extSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncUnsyncedLarge {
		t.Fatalf("externally modified large docLSPSyncState = %v, want lspSyncUnsyncedLarge", st)
	}

	// 3. Shrink buffer back <= MaxLSPFileBytes -> SyncDocument resumes normal LSP sync (DidOpen).
	shrunkSrc := "package demo\n\nfunc SmallAgain() {}\n"
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: shrunkSrc})
	eng.SyncDocument(doc)

	if doc.IsLargeFile() {
		t.Fatalf("expected LargeFile=false after shrinking back <= MaxLSPFileBytes")
	}
	if !doc.hasLSPClient() {
		t.Fatalf("expected LSP client re-attached after shrinking back <= MaxLSPFileBytes")
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncNormal {
		t.Fatalf("shrunk docLSPSyncState = %v, want lspSyncNormal", st)
	}
	waitForLogOccurrences(t, logPath, "textDocument/didOpen "+uri, 2)

	if err := eng.SaveFile(ctx, filePath); err != nil {
		t.Fatalf("SaveFile(shrunk): %v", err)
	}
	waitForLogOccurrences(t, logPath, "textDocument/didSave "+uri, 1)

	// 4. Grow directly past MaxLSPFileBytes WITHOUT calling SyncDocument first, then SaveFile:
	// SaveFile must still detach the prior small-file LSP overlay via DidClose!
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: largeSrc})
	if st := eng.docLSPSyncState(doc); st != lspSyncUnsyncedLarge {
		t.Fatalf("unsynced >2MiB buffer before SaveFile: got %v, want lspSyncUnsyncedLarge", st)
	}
	if err := eng.SaveFile(ctx, filePath); err != nil {
		t.Fatalf("SaveFile(direct large): %v", err)
	}
	waitForLogOccurrences(t, logPath, "textDocument/didClose "+uri, 2)
	waitForLogOccurrences(t, logPath, "workspace/didChangeWatchedFiles", 2)
	if !doc.IsLargeFile() || doc.hasLSPClient() {
		t.Fatalf("after direct large save: LargeFile=%v hasLSPClient=%v", doc.IsLargeFile(), doc.hasLSPClient())
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncCleanLargeOnDisk {
		t.Fatalf("after direct large save docLSPSyncState = %v, want lspSyncCleanLargeOnDisk", st)
	}
}

func TestUnsavedLargeFileNeverQueriesLSP(t *testing.T) {
	ws := t.TempDir()
	largePath := filepath.Join(ws, "big_test.go")
	baseSrc := "package demo\n\nfunc helper() {}\nfunc TestBig() { helper() }\n" +
		strings.Repeat("// filler\n", (MaxLSPFileBytes/10)+64)
	if err := os.WriteFile(largePath, []byte(baseSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(largePath)
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	// Make an unsaved in-memory edit on the >2 MiB document (call site on line index 3).
	helperOff := strings.LastIndex(doc.Buffer.String(), "helper()")
	doc.Buffer.EditRemote(editor.Edit{Start: helperOff, End: helperOff + len("helper"), Text: "second"})
	if !doc.Buffer.Modified() {
		t.Fatalf("expected large doc to be modified")
	}

	var defCalls atomic.Int32
	var astCalls atomic.Int32
	var gotReason string
	var gotSnapContainsSecond bool
	eng.navLSPStatusFn = func(*Document) (bool, string, bool) {
		// Even when LSP reports ready & idle with an active client, unsaved large file MUST NOT query LSP!
		return true, "", true
	}
	eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) {
		defCalls.Add(1)
		return []LocationInfo{{Path: largePath, RelPath: "big_test.go", Line: 3, Col: 6}}, nil
	}
	eng.navASTFn = func(_ context.Context, _ *Document, snap editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
		astCalls.Add(1)
		gotReason = reason
		gotSnapContainsSecond = strings.Contains(snap.Line(3), "second()")
		return &SmartNavResult{
			Symbol:         "second",
			Source:         NavSourceAST,
			FallbackReason: reason,
		}
	}

	// Empty AST hit -> must return StopReason cleanly (err == nil) and never call LSP.
	res, err := eng.SmartDefinitionAtOffset(context.Background(), doc, helperOff+1)
	if err != nil {
		t.Fatalf("SmartDefinitionAtOffset returned unexpected error: %v", err)
	}
	if defCalls.Load() != 0 {
		t.Fatalf("expected navDefQueryFn NOT to be called for unsaved large file, got %d calls", defCalls.Load())
	}
	if astCalls.Load() != 1 {
		t.Fatalf("expected navASTFn called once, got %d", astCalls.Load())
	}
	if gotReason != "unsaved_large_file" {
		t.Fatalf("AST reason = %q, want %q", gotReason, "unsaved_large_file")
	}
	if !gotSnapContainsSecond {
		t.Fatalf("expected AST snapshot to contain live unsaved edit 'second()'")
	}
	if res == nil || res.StopReason == "" {
		t.Fatalf("expected explicit StopReason when AST misses in unsaved large file, got %+v", res)
	}

	// NavigateRawDefinitionAtOffset must also never query LSP on unsaved large files.
	rawRes, err := eng.NavigateRawDefinitionAtOffset(context.Background(), doc, helperOff+1)
	if err != nil {
		t.Fatalf("NavigateRawDefinitionAtOffset returned unexpected error: %v", err)
	}
	if defCalls.Load() != 0 {
		t.Fatalf("NavigateRawDefinitionAtOffset must not query LSP on unsaved large file, got %d calls", defCalls.Load())
	}
	if rawRes == nil || rawRes.StopReason == "" {
		t.Fatalf("expected explicit StopReason from NavigateRawDefinitionAtOffset, got %+v", rawRes)
	}

	// When AST finds an exact match on the unsaved snapshot, return it directly without StopReason.
	eng.navASTFn = func(_ context.Context, _ *Document, _ editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
		return &SmartNavResult{
			Symbol:         "second",
			Direct:         &LocationInfo{Path: largePath, RelPath: "big_test.go", Line: 3, Col: 6},
			Source:         NavSourceAST,
			Confidence:     NavConfidenceExact,
			FallbackReason: reason,
		}
	}
	exactRes, err := eng.SmartDefinitionAtOffset(context.Background(), doc, helperOff+1)
	if err != nil {
		t.Fatalf("SmartDefinitionAtOffset(exact AST): %v", err)
	}
	if exactRes == nil || exactRes.Direct == nil || exactRes.Source != NavSourceAST || exactRes.Confidence != NavConfidenceExact || exactRes.StopReason != "" {
		t.Fatalf("unexpected exact AST result for unsaved large file: %+v", exactRes)
	}
	if defCalls.Load() != 0 {
		t.Fatalf("navDefQueryFn must remain at 0 calls, got %d", defCalls.Load())
	}

	// Save the >2 MiB doc -> now lspSyncCleanLargeOnDisk. Without a running LSP client,
	// it must run AST ("large_file"), never call LSP, and return an explicit StopReason on miss.
	if err := eng.SaveFile(context.Background(), largePath); err != nil {
		t.Fatalf("SaveFile(large): %v", err)
	}
	eng.navLSPStatusFn = func(*Document) (bool, string, bool) {
		return false, "", false
	}
	eng.navASTFn = func(_ context.Context, _ *Document, _ editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
		gotReason = reason
		return &SmartNavResult{Symbol: "second", Source: NavSourceAST, FallbackReason: reason}
	}
	cleanNoClientRes, err := eng.SmartDefinitionAtOffset(context.Background(), doc, helperOff+1)
	if err != nil {
		t.Fatalf("SmartDefinitionAtOffset(clean large, no client): %v", err)
	}
	if defCalls.Load() != 0 {
		t.Fatalf("clean large file without running client must not call LSP, got %d calls", defCalls.Load())
	}
	if gotReason != "large_file" {
		t.Fatalf("clean large file AST reason = %q, want %q", gotReason, "large_file")
	}
	if cleanNoClientRes == nil || cleanNoClientRes.StopReason == "" {
		t.Fatalf("expected StopReason for clean large file with no LSP client and AST miss, got %+v", cleanNoClientRes)
	}
}

func TestSmartNavRaceProtectsPhase2Implementations(t *testing.T) {
	ws := t.TempDir()
	ifacePath := filepath.Join(ws, "iface.go")
	implPath := filepath.Join(ws, "impl.go")
	callerPath := filepath.Join(ws, "caller.go")

	ifaceSrc := "package demo\n\ntype Greeter interface {\n\tGreet() string\n}\n"
	implSrc := "package demo\n\ntype RealGreeter struct{}\n\nfunc (RealGreeter) Greet() string { return \"hi\" }\n"
	callerSrc := "package demo\n\nfunc run(g Greeter) string {\n\treturn g.Greet()\n}\n"
	for p, src := range map[string]string{ifacePath: ifaceSrc, implPath: implSrc, callerPath: callerSrc} {
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	callerDoc, err := eng.GetOrOpenDocument(callerPath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.Index(callerSrc, "Greet") + 1

	var astCalls atomic.Int32
	eng.navRaceGrace = 40 * time.Millisecond
	eng.navLSPStatusFn = func(*Document) (bool, string, bool) {
		return true, "", true
	}
	eng.navDefQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// Returns Go interface method line (line 4 in iface.go).
		return []LocationInfo{{Path: ifacePath, RelPath: "iface.go", Line: 4, Col: 2}}, nil
	}
	eng.navImplQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
		// Intentionally 3x slower than navRaceGrace (120ms vs 40ms): MUST NOT be preempted by AST!
		select {
		case <-time.After(120 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []LocationInfo{
			{Path: ifacePath, RelPath: "iface.go", Line: 4, Col: 2},
			{Path: implPath, RelPath: "impl.go", Line: 5, Col: 20},
		}, nil
	}
	eng.navASTFn = func(context.Context, *Document, editor.Snapshot, uint64, int, string) *SmartNavResult {
		astCalls.Add(1)
		return &SmartNavResult{
			Symbol:     "Greet",
			Direct:     &LocationInfo{Path: ifacePath, RelPath: "iface.go", Line: 4, Col: 2},
			Source:     NavSourceAST,
			Confidence: NavConfidenceExact,
		}
	}

	var phasesMu sync.Mutex
	var phases []NavPhase
	ctx := WithNavPhaseCallback(context.Background(), func(p NavPhase) {
		phasesMu.Lock()
		phases = append(phases, p)
		phasesMu.Unlock()
	})

	res, err := eng.SmartDefinitionAtOffset(ctx, callerDoc, off)
	if err != nil {
		t.Fatalf("SmartDefinitionAtOffset: %v", err)
	}
	if astCalls.Load() != 0 {
		t.Fatalf("expected AST never to run during fast Phase 1 + slow Phase 2, got %d calls", astCalls.Load())
	}
	if res == nil || res.Direct == nil || !res.ResolvedToImpl {
		t.Fatalf("expected direct ResolvedToImpl result, got %+v", res)
	}
	if filepath.Clean(res.Direct.Path) != filepath.Clean(implPath) || res.Direct.Line != 5 {
		t.Fatalf("expected jump to %s:5, got %+v", implPath, res.Direct)
	}
	if res.Source != NavSourceLSP || res.Confidence != NavConfidenceExact {
		t.Fatalf("expected Source=lsp Confidence=exact, got Source=%q Confidence=%q", res.Source, res.Confidence)
	}
	phasesMu.Lock()
	gotPhases := slices.Clone(phases)
	phasesMu.Unlock()
	if !slices.Equal(gotPhases, []NavPhase{NavPhaseDefinition, NavPhaseImplementations}) {
		t.Fatalf("phases = %v, want [definition implementations]", gotPhases)
	}
}

func TestSmartNavRaceExactASTPreemptsSlowDefinition(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "slow.go")
	src := "package demo\n\nfunc target() {}\nfunc main() { target() }\n"
	if err := os.WriteFile(filePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(filePath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.LastIndex(src, "target") + 1

	defCanceled := make(chan struct{}, 1)
	eng.navRaceGrace = 30 * time.Millisecond
	eng.navLSPStatusFn = func(*Document) (bool, string, bool) {
		return true, "", true
	}
	eng.navDefQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
		select {
		case <-time.After(500 * time.Millisecond):
			return []LocationInfo{{Path: filePath, RelPath: "slow.go", Line: 3, Col: 6}}, nil
		case <-ctx.Done():
			select {
			case defCanceled <- struct{}{}:
			default:
			}
			return nil, ctx.Err()
		}
	}
	eng.navASTFn = func(ctx context.Context, _ *Document, _ editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			return nil
		}
		return &SmartNavResult{
			Symbol:         "target",
			Direct:         &LocationInfo{Path: filePath, RelPath: "slow.go", Line: 3, Col: 6},
			Source:         NavSourceAST,
			Confidence:     NavConfidenceExact,
			FallbackReason: reason,
		}
	}

	var phasesMu sync.Mutex
	var phases []NavPhase
	ctx := WithNavPhaseCallback(context.Background(), func(p NavPhase) {
		phasesMu.Lock()
		phases = append(phases, p)
		phasesMu.Unlock()
	})

	start := time.Now()
	res, err := eng.SmartDefinitionAtOffset(ctx, doc, off)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SmartDefinitionAtOffset: %v", err)
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("expected exact AST preemption well before 500ms slow LSP, took %v", elapsed)
	}
	if res == nil || res.Direct == nil || res.Source != NavSourceAST || res.Confidence != NavConfidenceExact || res.FallbackReason != "lsp_slow" {
		t.Fatalf("unexpected preempted AST result: %+v", res)
	}

	select {
	case <-defCanceled:
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("expected slow Definition child context to be canceled after exact AST preemption")
	}

	phasesMu.Lock()
	gotPhases := slices.Clone(phases)
	phasesMu.Unlock()
	if !slices.Equal(gotPhases, []NavPhase{NavPhaseDefinition, NavPhaseASTFallback}) {
		t.Fatalf("phases = %v, want [definition ast_fallback]", gotPhases)
	}
}

func TestSmartNavRaceCandidateASTDoesNotPreemptLSP(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "cand.go")
	src := "package demo\n\nfunc target() {}\nfunc main() { target() }\n"
	if err := os.WriteFile(filePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(filePath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.LastIndex(src, "target") + 1

	t.Run("waits_for_precise_lsp", func(t *testing.T) {
		var defWasCanceled atomic.Bool
		eng.navRaceGrace = 30 * time.Millisecond
		eng.navLSPStatusFn = func(*Document) (bool, string, bool) {
			return true, "", true
		}
		eng.navDefQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
			select {
			case <-time.After(80 * time.Millisecond):
				return []LocationInfo{{Path: filePath, RelPath: "cand.go", Line: 3, Col: 6}}, nil
			case <-ctx.Done():
				defWasCanceled.Store(true)
				return nil, ctx.Err()
			}
		}
		eng.navASTFn = func(ctx context.Context, _ *Document, _ editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
			select {
			case <-time.After(5 * time.Millisecond):
			case <-ctx.Done():
				return nil
			}
			return &SmartNavResult{
				Symbol: "target",
				Choices: []NavChoice{
					{Location: LocationInfo{Path: filePath, RelPath: "cand.go", Line: 3, Col: 6}, Kind: "def"},
				},
				Source:         NavSourceAST,
				Confidence:     NavConfidenceCandidate,
				FallbackReason: reason,
			}
		}

		res, err := eng.SmartDefinitionAtOffset(context.Background(), doc, off)
		if err != nil {
			t.Fatalf("SmartDefinitionAtOffset: %v", err)
		}
		if defWasCanceled.Load() {
			t.Fatalf("candidate AST must NOT cancel in-flight LSP Definition")
		}
		if res == nil || res.Direct == nil || res.Source != NavSourceLSP || res.Confidence != NavConfidenceExact {
			t.Fatalf("expected precise LSP result after candidate AST did not preempt, got %+v", res)
		}
	})

	t.Run("falls_back_to_saved_candidate_if_lsp_returns_empty", func(t *testing.T) {
		var astCalls atomic.Int32
		eng.navRaceGrace = 25 * time.Millisecond
		eng.navLSPStatusFn = func(*Document) (bool, string, bool) {
			return true, "", true
		}
		eng.navDefQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
			select {
			case <-time.After(70 * time.Millisecond):
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		eng.navASTFn = func(_ context.Context, _ *Document, _ editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
			astCalls.Add(1)
			return &SmartNavResult{
				Symbol: "target",
				Choices: []NavChoice{
					{Location: LocationInfo{Path: filePath, RelPath: "cand.go", Line: 3, Col: 6}, Kind: "def"},
				},
				Source:         NavSourceAST,
				Confidence:     NavConfidenceCandidate,
				FallbackReason: reason,
			}
		}

		res, err := eng.SmartDefinitionAtOffset(context.Background(), doc, off)
		if err != nil {
			t.Fatalf("SmartDefinitionAtOffset: %v", err)
		}
		if astCalls.Load() != 1 {
			t.Fatalf("expected saved candidate AST reused without re-running, got %d AST calls", astCalls.Load())
		}
		if res == nil || res.Source != NavSourceAST || res.Confidence != NavConfidenceCandidate || len(res.Choices) != 1 {
			t.Fatalf("expected saved candidate AST fallback when LSP returned empty, got %+v", res)
		}
	})
}

func TestSmartNavCanceledNeverFallsBackToAST(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "cancel.go")
	src := "package demo\n\ntype Runner interface {\n\tRun()\n}\nfunc call(r Runner) { r.Run() }\n"
	if err := os.WriteFile(filePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(filePath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.LastIndex(src, "Run") + 1

	t.Run("already_canceled", func(t *testing.T) {
		var astCalls atomic.Int32
		var defCalls atomic.Int32
		eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }
		eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) {
			defCalls.Add(1)
			return nil, nil
		}
		eng.navASTFn = func(context.Context, *Document, editor.Snapshot, uint64, int, string) *SmartNavResult {
			astCalls.Add(1)
			return &SmartNavResult{Direct: &LocationInfo{Path: filePath, Line: 3, Col: 2}, Source: NavSourceAST, Confidence: NavConfidenceExact}
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := eng.SmartDefinitionAtOffset(ctx, doc, off)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
		}
		if astCalls.Load() != 0 || defCalls.Load() != 0 {
			t.Fatalf("expected 0 AST and 0 Def calls on pre-canceled ctx, got ast=%d def=%d", astCalls.Load(), defCalls.Load())
		}
	})

	t.Run("canceled_during_phase1_definition", func(t *testing.T) {
		var astCalls atomic.Int32
		eng.navRaceGrace = 200 * time.Millisecond
		eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }
		eng.navDefQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		eng.navASTFn = func(context.Context, *Document, editor.Snapshot, uint64, int, string) *SmartNavResult {
			astCalls.Add(1)
			return &SmartNavResult{Direct: &LocationInfo{Path: filePath, Line: 3, Col: 2}, Source: NavSourceAST, Confidence: NavConfidenceExact}
		}

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(25*time.Millisecond, cancel)
		res, err := eng.SmartDefinitionAtOffset(ctx, doc, off)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
		}
		if astCalls.Load() != 0 {
			t.Fatalf("canceled Definition must NEVER fall back to AST, got %d AST calls", astCalls.Load())
		}
	})

	t.Run("canceled_during_phase2_implementations", func(t *testing.T) {
		var astCalls atomic.Int32
		eng.navRaceGrace = 200 * time.Millisecond
		eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }
		eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) {
			return []LocationInfo{{Path: filePath, RelPath: "cancel.go", Line: 3, Col: 2}}, nil
		}
		eng.navImplQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		eng.navASTFn = func(context.Context, *Document, editor.Snapshot, uint64, int, string) *SmartNavResult {
			astCalls.Add(1)
			return &SmartNavResult{Direct: &LocationInfo{Path: filePath, Line: 3, Col: 2}, Source: NavSourceAST, Confidence: NavConfidenceExact}
		}

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(25*time.Millisecond, cancel)
		res, err := eng.SmartDefinitionAtOffset(ctx, doc, off)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
		}
		if astCalls.Load() != 0 {
			t.Fatalf("canceled Phase 2 Implementations must NEVER fall back to AST, got %d AST calls", astCalls.Load())
		}
	})
}

func TestDefinitionAtOffsetStaysPureLSPForRename(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "rename_guard.go")
	src := "package demo\n\ntype User struct { Name string `json:\"name\"` }\nfunc f(u User) string { return u.Name }\n"
	if err := os.WriteFile(filePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(filePath)
	if err != nil {
		t.Fatal(err)
	}

	var astCalls atomic.Int32
	eng.navASTFn = func(context.Context, *Document, editor.Snapshot, uint64, int, string) *SmartNavResult {
		astCalls.Add(1)
		return &SmartNavResult{
			Symbol:     "Name",
			Direct:     &LocationInfo{Path: filePath, RelPath: "rename_guard.go", Line: 3, Col: 20},
			Source:     NavSourceAST,
			Confidence: NavConfidenceExact,
		}
	}

	// No LSP is running: DefinitionAtOffset MUST return an error and NEVER invoke AST fallback.
	off := strings.LastIndex(src, "Name") + 1
	locs, err := eng.DefinitionAtOffset(context.Background(), doc, off)
	if err == nil || len(locs) != 0 {
		t.Fatalf("expected pure LSP error when LSP unavailable, got locs=%+v err=%v", locs, err)
	}
	if astCalls.Load() != 0 {
		t.Fatalf("DefinitionAtOffset must NEVER call AST fallback (protects Rename/struct-tag sync), got %d calls", astCalls.Load())
	}

	// Unsaved large file must also fail explicitly in pure Definition/DefinitionAtOffset rather than querying stale disk LSP.
	largeSrc := src + strings.Repeat("// pad\n", (MaxLSPFileBytes/7)+64)
	doc.Buffer.EditRemote(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: largeSrc})
	if _, err := eng.DefinitionAtOffset(context.Background(), doc, off); err == nil {
		t.Fatalf("expected error from DefinitionAtOffset on unsaved >2MiB file")
	}
	if astCalls.Load() != 0 {
		t.Fatalf("DefinitionAtOffset must NEVER call AST fallback on unsaved large file, got %d calls", astCalls.Load())
	}
}

func TestReadDocumentLinesPrefersOpenUnsavedSnapshot(t *testing.T) {
	ws := t.TempDir()
	openPath := filepath.Join(ws, "open.go")
	closedPath := filepath.Join(ws, "closed.go")

	if err := os.WriteFile(openPath, []byte("disk-1\ndisk-2\ndisk-3\ndisk-4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(closedPath, []byte("line-1\r\nline-2\r\nline-3\r\nline-4\r\nline-5\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(openPath)
	if err != nil {
		t.Fatal(err)
	}
	// Modify open buffer without saving to disk.
	doc.Buffer.EditRemote(editor.Edit{
		Start: 0,
		End:   doc.Buffer.Len(),
		Text:  "mem-1\nmem-2\nmem-3\nmem-4\n",
	})

	gotOpen := eng.ReadDocumentLines(openPath, 2, 2)
	if !slices.Equal(gotOpen, []string{"mem-2", "mem-3"}) {
		t.Fatalf("ReadDocumentLines(open modified) = %q, want [mem-2 mem-3]", gotOpen)
	}
	if gotOOB := eng.ReadDocumentLines(openPath, 99, 5); gotOOB != nil {
		t.Fatalf("expected nil for out-of-range start line, got %q", gotOOB)
	}

	// Unopened disk file reads bounded lines with CRLF stripped.
	gotClosed := eng.ReadDocumentLines(closedPath, 2, 3)
	if !slices.Equal(gotClosed, []string{"line-2", "line-3", "line-4"}) {
		t.Fatalf("ReadDocumentLines(closed disk) = %q, want [line-2 line-3 line-4]", gotClosed)
	}
	if gotZero := eng.ReadDocumentLines(closedPath, 1, 0); gotZero != nil {
		t.Fatalf("expected nil for count=0, got %q", gotZero)
	}

	// Verify offsetToLSPPosSnapshot computes UTF-16 columns accurately with CJK and emoji prefixes.
	utfBuf := editor.NewBuffer("package demo\nconst s = \"你好😀\" + Target\n")
	snap := utfBuf.Snapshot()
	targetOff := strings.Index(snap.String(), "Target")
	pos := offsetToLSPPosSnapshot(snap, targetOff)
	// Line 1: `const s = "` (11) + `你好` (2 UTF-16 units) + `😀` (2 UTF-16 units) + `" + ` (4) = 19
	if pos.Line != 1 || pos.Character != 19 {
		t.Fatalf("offsetToLSPPosSnapshot(CJK+emoji) = %+v, want {Line:1 Character:19}", pos)
	}
}

type navFakeLSPConfig struct {
	LogPath        string             `json:"log_path"`
	Mode           string             `json:"mode"` // "closed_poison", "utf16_col", "rename_guard"
	DefinitionLocs []lsp.Location     `json:"definition_locs,omitempty"`
	TypeDefLocs    []lsp.Location     `json:"typedef_locs,omitempty"`
	RenameEdit     *lsp.WorkspaceEdit `json:"rename_edit,omitempty"`
	PrepareName    string             `json:"prepare_name,omitempty"`
	HelpersURI     string             `json:"helpers_uri,omitempty"`
}

// TestHelperNavFakeLSPServer is a subprocess fake LSP used by nav_sync_race_test.go
// when GODE_NAV_FAKE_LSP_CONFIG points to a JSON config file.
func TestHelperNavFakeLSPServer(t *testing.T) {
	cfgPath := os.Getenv("GODE_NAV_FAKE_LSP_CONFIG")
	if cfgPath == "" {
		return
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		os.Exit(1)
	}
	var cfg navFakeLSPConfig
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		os.Exit(1)
	}

	logEvent := func(line string) {
		if cfg.LogPath == "" {
			return
		}
		f, err := os.OpenFile(cfg.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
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

	// Track active overlays (URI -> text) like gopls so we can faithfully reproduce
	// stale overlay poisoning if a closed Document sends didOpen!
	overlays := make(map[string]string)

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
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		switch msg.Method {
		case "initialize":
			logEvent("initialize")
			writeResp(msg.ID, map[string]any{
				"capabilities": map[string]any{
					"definitionProvider":     true,
					"typeDefinitionProvider": true,
					"renameProvider":         map[string]any{"prepareProvider": true},
				},
			})
		case "shutdown":
			logEvent("shutdown")
			writeResp(msg.ID, nil)
		case "exit":
			os.Exit(0)
		case "textDocument/didOpen":
			var p struct {
				TextDocument struct {
					URI  string `json:"uri"`
					Text string `json:"text"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			overlays[p.TextDocument.URI] = p.TextDocument.Text
			logEvent("textDocument/didOpen " + p.TextDocument.URI)
		case "textDocument/didChange":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if len(p.ContentChanges) > 0 {
				overlays[p.TextDocument.URI] = p.ContentChanges[len(p.ContentChanges)-1].Text
			}
			logEvent("textDocument/didChange " + p.TextDocument.URI)
		case "textDocument/didClose":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			delete(overlays, p.TextDocument.URI)
			logEvent("textDocument/didClose " + p.TextDocument.URI)
		case "workspace/didChangeWatchedFiles":
			var p struct {
				Changes []lsp.FileEvent `json:"changes"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			for _, ch := range p.Changes {
				logEvent(fmt.Sprintf("workspace/didChangeWatchedFiles %s %d", ch.URI, ch.Type))
			}
		case "textDocument/definition":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logEvent("textDocument/definition " + p.TextDocument.URI)
			if cfg.Mode == "closed_poison" {
				text, hasOverlay := overlays[p.TextDocument.URI]
				if !hasOverlay {
					if raw, rErr := os.ReadFile(lsp.URIToPath(p.TextDocument.URI)); rErr == nil {
						text = string(raw)
					}
				}
				targetLine := 1 // 0-based line 1 -> helper()
				if strings.Contains(text, "second()") {
					targetLine = 2 // 0-based line 2 -> second()
				}
				writeResp(msg.ID, []lsp.Location{{
					URI: cfg.HelpersURI,
					Range: lsp.Range{
						Start: lsp.Position{Line: targetLine, Character: 5},
						End:   lsp.Position{Line: targetLine, Character: 11},
					},
				}})
				continue
			}
			writeResp(msg.ID, cfg.DefinitionLocs)
		case "textDocument/typeDefinition":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logEvent("textDocument/typeDefinition " + p.TextDocument.URI)
			writeResp(msg.ID, cfg.TypeDefLocs)
		case "textDocument/prepareRename":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logEvent("textDocument/prepareRename " + p.TextDocument.URI)
			writeResp(msg.ID, map[string]any{
				"placeholder": cfg.PrepareName,
				"range": lsp.Range{
					Start: lsp.Position{Line: 1, Character: 0},
					End:   lsp.Position{Line: 1, Character: len(cfg.PrepareName)},
				},
			})
		case "textDocument/rename":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			logEvent("textDocument/rename " + p.TextDocument.URI)
			writeResp(msg.ID, cfg.RenameEdit)
		default:
			if len(msg.ID) > 0 {
				writeResp(msg.ID, nil)
			}
		}
	}
}

func startNavFakeLSP(t *testing.T, eng *Engine, cfg navFakeLSPConfig) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "nav-fake-lsp.json")
	if cfg.LogPath == "" {
		cfg.LogPath = filepath.Join(t.TempDir(), "nav-fake-lsp.log")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODE_NAV_FAKE_LSP_CONFIG", cfgPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverCfg := lsp.ServerConfig{
		Name:       "nav-fake-go",
		Command:    exe,
		Args:       []string{"-test.run=^TestHelperNavFakeLSPServer$"},
		LanguageID: "go",
	}
	if err := eng.StartLSP(ctx, serverCfg); err != nil {
		t.Fatalf("StartLSP(nav-fake-go): %v", err)
	}
	t.Setenv("GODE_NAV_FAKE_LSP_CONFIG", "")
	return cfg.LogPath
}

func TestSaveConcurrentEditPreservesModifiedAndUnsynced(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "app.go")
	initial := "package demo\n"
	if err := os.WriteFile(p, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(p)
	if err != nil {
		t.Fatal(err)
	}

	// Edit buffer to ~9 MiB so os.WriteFile takes measurable time and we can race an edit mid-save.
	largeSrc := "package demo\nfunc f(){helper()}\n" + strings.Repeat("// padding 1234567890\n", 400000)
	doc.Buffer.Edit(editor.Edit{Start: 0, End: doc.Buffer.Len(), Text: largeSrc})
	off := strings.Index(largeSrc, "helper")

	done := make(chan error, 1)
	go func() {
		done <- eng.SaveFile(context.Background(), p)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if info, sErr := os.Stat(p); sErr == nil && info.Size() != int64(len(initial)) {
			break
		}
	}
	doc.Buffer.Edit(editor.Edit{Start: off, End: off + len("helper"), Text: "second"})

	if err := <-done; err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	diskData, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	diskSym := string(diskData[off : off+6])
	bufSym := doc.Buffer.Slice(off, off+6)
	if diskSym != bufSym {
		if !doc.Buffer.Modified() {
			t.Fatalf("newer concurrent edit wrongly marked saved: disk=%q buffer=%q version=%d", diskSym, bufSym, doc.Buffer.Version())
		}
		if st := eng.docLSPSyncState(doc); st != lspSyncUnsyncedLarge {
			t.Fatalf("docLSPSyncState after concurrent edit = %v, want lspSyncUnsyncedLarge", st)
		}
	}

	// Even if anything ever called MarkSaved() after a version drift, diskSavedVer must still
	// force docLSPSyncState to lspSyncUnsyncedLarge until a matching save occurs.
	if err := eng.SaveFile(context.Background(), p); err != nil {
		t.Fatalf("SaveFile(clean): %v", err)
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncCleanLargeOnDisk {
		t.Fatalf("after clean large save: docLSPSyncState = %v, want lspSyncCleanLargeOnDisk", st)
	}
	doc.Buffer.Edit(editor.Edit{Start: off, End: off + 6, Text: "thirds"})
	doc.Buffer.MarkSaved() // simulate hypothetical race with MarkSaved
	if st := eng.docLSPSyncState(doc); st != lspSyncUnsyncedLarge {
		t.Fatalf("version drift past diskSavedVer must force lspSyncUnsyncedLarge, got %v", st)
	}

	// Verify hotReloadCleanBuffer updates diskSavedVer cleanly so externally modified clean
	// large files transition cleanly to lspSyncCleanLargeOnDisk.
	if err := eng.SaveFile(context.Background(), p); err != nil {
		t.Fatalf("SaveFile(reset): %v", err)
	}
	extLarge := strings.Replace(largeSrc, "helper", "fourth", 1)
	if err := os.WriteFile(p, []byte(extLarge), 0o644); err != nil {
		t.Fatal(err)
	}
	if rel := eng.hotReloadCleanBuffer(p); rel == "" {
		t.Fatalf("expected hotReloadCleanBuffer to reload clean large file")
	}
	if doc.Buffer.Modified() {
		t.Fatalf("expected buffer unmodified after hotReloadCleanBuffer")
	}
	if st := eng.docLSPSyncState(doc); st != lspSyncCleanLargeOnDisk {
		t.Fatalf("after hotReloadCleanBuffer(large): docLSPSyncState = %v, want lspSyncCleanLargeOnDisk", st)
	}
}

func TestClosedDocumentCannotPoisonLSP(t *testing.T) {
	ws := t.TempDir()
	aPath := filepath.Join(ws, "a.go")
	helpersPath := filepath.Join(ws, "helpers.go")
	srcA := "package demo\nfunc f(){ helper() }\n"
	srcHelpers := "package demo\nfunc helper(){}\nfunc second(){}\n"
	if err := os.WriteFile(aPath, []byte(srcA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helpersPath, []byte(srcHelpers), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	logPath := startNavFakeLSP(t, eng, navFakeLSPConfig{
		Mode:       "closed_poison",
		HelpersURI: lsp.PathToURI(filepath.Clean(helpersPath)),
	})

	ctx := context.Background()
	one, err := eng.GetOrOpenDocument(aPath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.Index(srcA, "helper") + 1
	locs, err := eng.DefinitionAtOffset(ctx, one, off)
	if err != nil || len(locs) == 0 || locs[0].Line != 2 {
		t.Fatalf("initial DefinitionAtOffset(one) = (%+v, %v), want line 2", locs, err)
	}

	eng.CloseDocument(aPath)
	uriA := lsp.PathToURI(filepath.Clean(aPath))
	waitForLogOccurrences(t, logPath, "textDocument/didClose "+uriA, 1)

	if err := os.WriteFile(aPath, []byte(strings.Replace(srcA, "helper", "second", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	two, err := eng.GetOrOpenDocument(aPath)
	if err != nil {
		t.Fatal(err)
	}
	locs, err = eng.DefinitionAtOffset(ctx, two, off)
	if err != nil || len(locs) == 0 || locs[0].Line != 3 {
		t.Fatalf("DefinitionAtOffset(two) before stale calls = (%+v, %v), want line 3", locs, err)
	}
	waitForLogOccurrences(t, logPath, "textDocument/didOpen "+uriA, 2)

	// Stale canceled AND uncanceled queries + SyncDocument on closed doc `one` must NEVER
	// reattach `one` or send didOpen/didChange that overwrites `two` in LSP!
	deadCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := eng.DefinitionAtOffset(deadCtx, one, off); !errors.Is(err, context.Canceled) {
		t.Fatalf("DefinitionAtOffset(dead, closed) err = %v, want context.Canceled", err)
	}
	if _, err := eng.DefinitionAtOffset(ctx, one, off); !errors.Is(err, context.Canceled) {
		t.Fatalf("DefinitionAtOffset(live, closed) err = %v, want context.Canceled", err)
	}
	if _, err := eng.SmartDefinitionAtOffset(ctx, one, off); !errors.Is(err, context.Canceled) {
		t.Fatalf("SmartDefinitionAtOffset(live, closed) err = %v, want context.Canceled", err)
	}
	if _, err := eng.ImplementationsAtOffset(ctx, one, off); !errors.Is(err, context.Canceled) {
		t.Fatalf("ImplementationsAtOffset(live, closed) err = %v, want context.Canceled", err)
	}
	if _, err := eng.PrepareRenameAtOffset(ctx, one, off); !errors.Is(err, context.Canceled) {
		t.Fatalf("PrepareRenameAtOffset(live, closed) err = %v, want context.Canceled", err)
	}
	eng.SyncDocument(one)

	if one.hasLSPClient() {
		t.Fatalf("closed doc reattached lspClient!")
	}
	locs, err = eng.DefinitionAtOffset(ctx, two, off)
	if err != nil || len(locs) == 0 || locs[0].Line != 3 {
		t.Fatalf("DefinitionAtOffset(two) after stale closed-doc calls = (%+v, %v), want line 3", locs, err)
	}
	rawLog, _ := os.ReadFile(logPath)
	if gotOpens := strings.Count(string(rawLog), "textDocument/didOpen "+uriA); gotOpens != 2 {
		t.Fatalf("expected exactly 2 didOpen events (one + two), got %d:\n%s", gotOpens, string(rawLog))
	}
}

func TestSameLineUseIsNotSelfDeclaration(t *testing.T) {
	ws := t.TempDir()
	asciiPath := filepath.Join(ws, "same_line.go")
	asciiSrc := "package demo\nfunc f(){ x:=1; _=x }\n"
	utfPath := filepath.Join(ws, "same_line_utf8.go")
	utfSrc := "package demo\nfunc f(){ /*中文😀*/ value:=1; _=value }\n"
	if err := os.WriteFile(asciiPath, []byte(asciiSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(utfPath, []byte(utfSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	asciiDoc, err := eng.GetOrOpenDocument(asciiPath)
	if err != nil {
		t.Fatal(err)
	}
	utfDoc, err := eng.GetOrOpenDocument(utfPath)
	if err != nil {
		t.Fatal(err)
	}

	eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }

	// ASCII line: `func f(){ x:=1; _=x }` -> decl x is at 1-based byte col 11.
	eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) {
		return []LocationInfo{{Path: asciiPath, RelPath: "same_line.go", Line: 2, Col: 11}}, nil
	}
	useRes, err := eng.SmartDefinitionAtOffset(context.Background(), asciiDoc, strings.LastIndex(asciiSrc, "x"))
	if err != nil || useRes == nil || useRes.Direct == nil {
		t.Fatalf("SmartDefinitionAtOffset(use x) = (%+v, %v)", useRes, err)
	}
	if useRes.IsSelfDeclaration {
		t.Fatalf("same-line use `x` wrongly marked IsSelfDeclaration=true: %+v", useRes)
	}
	declRes, err := eng.SmartDefinitionAtOffset(context.Background(), asciiDoc, strings.Index(asciiSrc, "x:="))
	if err != nil || declRes == nil || !declRes.IsSelfDeclaration {
		t.Fatalf("declaration `x` should be IsSelfDeclaration=true, got (%+v, %v)", declRes, err)
	}

	// UTF-8 + emoji line: `func f(){ /*中文😀*/ value:=1; _=value }`
	// Decl `value` starts at 0-based byte col 25 -> 1-based byte col 26.
	declCol := utfDoc.Buffer.Pos(strings.Index(utfSrc, "value:=")).Col + 1
	eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) {
		return []LocationInfo{{Path: utfPath, RelPath: "same_line_utf8.go", Line: 2, Col: declCol}}, nil
	}
	utfUseRes, err := eng.SmartDefinitionAtOffset(context.Background(), utfDoc, strings.LastIndex(utfSrc, "value")+2)
	if err != nil || utfUseRes == nil || utfUseRes.Direct == nil {
		t.Fatalf("SmartDefinitionAtOffset(use value) = (%+v, %v)", utfUseRes, err)
	}
	if utfUseRes.IsSelfDeclaration {
		t.Fatalf("same-line UTF-8 use `value` wrongly marked IsSelfDeclaration=true: %+v", utfUseRes)
	}
	utfDeclRes, err := eng.SmartDefinitionAtOffset(context.Background(), utfDoc, strings.Index(utfSrc, "value:=")+2)
	if err != nil || utfDeclRes == nil || !utfDeclRes.IsSelfDeclaration {
		t.Fatalf("UTF-8 declaration `value` should be IsSelfDeclaration=true, got (%+v, %v)", utfDeclRes, err)
	}

	// Edge case: def.Col == 0 gracefully falls back to same-line check.
	eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) {
		return []LocationInfo{{Path: asciiPath, RelPath: "same_line.go", Line: 2, Col: 0}}, nil
	}
	zeroColRes, err := eng.SmartDefinitionAtOffset(context.Background(), asciiDoc, strings.Index(asciiSrc, "x:="))
	if err != nil || zeroColRes == nil || !zeroColRes.IsSelfDeclaration {
		t.Fatalf("def.Col==0 same-line should fall back to IsSelfDeclaration=true, got (%+v, %v)", zeroColRes, err)
	}
}

func TestBlockedFallbackRestoresDefinitionPhase(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "a.go")
	src := "package demo\nfunc f(x any){x.Run()}\n"
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(p)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.LastIndex(src, "Run")

	for _, tc := range []struct {
		name   string
		astRes *SmartNavResult
	}{
		{
			name:   "candidate_ast",
			astRes: &SmartNavResult{Confidence: NavConfidenceCandidate, Choices: []NavChoice{{Kind: "def"}}},
		},
		{
			name:   "empty_ast",
			astRes: &SmartNavResult{Source: NavSourceAST},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng.navRaceGrace = 10 * time.Millisecond
			eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }
			eng.navDefQueryFn = func(ctx context.Context, _ *Document, _, _ int) ([]LocationInfo, error) {
				select {
				case <-time.After(65 * time.Millisecond):
					return []LocationInfo{{Path: p, RelPath: "a.go", Line: 1, Col: 1}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			eng.navASTFn = func(context.Context, *Document, editor.Snapshot, uint64, int, string) *SmartNavResult {
				return tc.astRes
			}

			var mu sync.Mutex
			var phases []NavPhase
			ctx := WithNavPhaseCallback(context.Background(), func(phase NavPhase) {
				mu.Lock()
				phases = append(phases, phase)
				mu.Unlock()
			})
			res, err := eng.SmartDefinitionAtOffset(ctx, doc, off)
			if err != nil || res == nil || res.Source != NavSourceLSP {
				t.Fatalf("SmartDefinitionAtOffset = (%+v, %v), want LSP result", res, err)
			}
			mu.Lock()
			gotPhases := slices.Clone(phases)
			mu.Unlock()
			wantPhases := []NavPhase{NavPhaseDefinition, NavPhaseASTFallback, NavPhaseDefinition}
			if !slices.Equal(gotPhases, wantPhases) {
				t.Fatalf("phases = %v, want %v", gotPhases, wantPhases)
			}
		})
	}
}

func TestLargeFileSecondaryFallbackPreservesStopReason(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "big.go")
	src := "package demo\nfunc f(){Missing()}\n" + strings.Repeat("// pad row 12\n", 165000)
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	doc, err := eng.GetOrOpenDocument(p)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.Index(src, "Missing")

	for _, stage := range []string{"clean-absent", "clean-ready", "clean-progress", "clean-ready-no-reason", "dirty"} {
		t.Run(stage, func(t *testing.T) {
			var astCalls atomic.Int32
			eng.navASTFn = func(_ context.Context, _ *Document, _ editor.Snapshot, _ uint64, _ int, reason string) *SmartNavResult {
				astCalls.Add(1)
				stop := "scan budget exceeded"
				if stage == "clean-ready-no-reason" {
					stop = ""
				}
				return &SmartNavResult{
					Symbol:         "Missing",
					Source:         NavSourceAST,
					FallbackReason: reason,
					StopReason:     stop,
				}
			}
			switch stage {
			case "clean-absent":
				eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return false, "", false }
				eng.navDefQueryFn = nil
			case "clean-ready", "clean-ready-no-reason":
				eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }
				eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) { return nil, nil }
			case "clean-progress":
				eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "loading", true }
				eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) { return nil, nil }
			case "dirty":
				doc.Buffer.Edit(editor.Edit{Start: doc.Buffer.Len(), End: doc.Buffer.Len(), Text: "\n"})
				eng.navLSPStatusFn = func(*Document) (bool, string, bool) { return true, "", true }
				eng.navDefQueryFn = func(context.Context, *Document, int, int) ([]LocationInfo, error) { return nil, nil }
			}

			res, err := eng.SmartDefinitionAtOffset(context.Background(), doc, off)
			if err != nil {
				t.Fatalf("stage=%s unexpected err: %v", stage, err)
			}
			if res == nil || res.StopReason == "" {
				t.Fatalf("stage=%s expected non-empty StopReason, got %+v", stage, res)
			}
			if (stage == "clean-ready" || stage == "clean-progress") && res.StopReason != "scan budget exceeded" {
				t.Fatalf("stage=%s StopReason = %q, want %q", stage, res.StopReason, "scan budget exceeded")
			}
			if stage == "clean-progress" && astCalls.Load() != 1 {
				t.Fatalf("clean-progress should reuse prior AST StopReason without re-running AST, got %d calls", astCalls.Load())
			}
		})
	}
}

func TestRenameBlockedOnUnsyncedLargeDoc(t *testing.T) {
	t.Run("unsynced_large_source_blocks_prepare_and_rename", func(t *testing.T) {
		ws := t.TempDir()
		mainPath := filepath.Join(ws, "main.go")
		modelsPath := filepath.Join(ws, "models.go")
		modelsSrc := "package demo\ntype A struct{ ID int }\ntype B struct{ ID int }\n"
		mainSrc := "package demo\nfunc f(a A,b B){ _=a.ID }\n" + strings.Repeat("// row 1234567890\n", 165000)
		if err := os.WriteFile(modelsPath, []byte(modelsSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mainPath, []byte(mainSrc), 0o644); err != nil {
			t.Fatal(err)
		}

		eng, err := New(ws, "headless")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer eng.Close()

		logPath := startNavFakeLSP(t, eng, navFakeLSPConfig{
			Mode:        "rename_guard",
			PrepareName: "ID",
			RenameEdit: &lsp.WorkspaceEdit{
				Changes: map[string][]lsp.TextEdit{
					lsp.PathToURI(filepath.Clean(modelsPath)): {
						{
							Range: lsp.Range{
								Start: lsp.Position{Line: 1, Character: 15},
								End:   lsp.Position{Line: 1, Character: 17},
							},
							NewText: "No",
						},
					},
				},
			},
		})

		doc, err := eng.GetOrOpenDocument(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		off := strings.Index(mainSrc, "a.ID")
		// Mutate `a.ID` -> `b.ID` in memory without saving (>2 MiB unsynced).
		doc.Buffer.Edit(editor.Edit{Start: off, End: off + 1, Text: "b"})

		if name, err := eng.PrepareRenameAtOffset(context.Background(), doc, off+2); err == nil {
			t.Fatalf("PrepareRenameAtOffset should fail on unsynced >2MiB doc, got name=%q", name)
		}
		if files, err := eng.RenameAtOffset(context.Background(), doc, off+2, "No"); err == nil {
			t.Fatalf("RenameAtOffset should fail on unsynced >2MiB doc, got files=%v", files)
		}
		data, err := os.ReadFile(modelsPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != modelsSrc {
			t.Fatalf("models.go was modified despite unsynced large source:\n%s", string(data))
		}
		rawLog, _ := os.ReadFile(logPath)
		if strings.Contains(string(rawLog), "textDocument/prepareRename") || strings.Contains(string(rawLog), "textDocument/rename") {
			t.Fatalf("LSP should never receive prepareRename/rename for unsynced >2MiB doc:\n%s", string(rawLog))
		}

		// Saving the large file notifies LSP immediately via workspace/didChangeWatchedFiles with URI + FileChanged(2).
		if err := eng.SaveFile(context.Background(), mainPath); err != nil {
			t.Fatalf("SaveFile(large): %v", err)
		}
		wantWatch := fmt.Sprintf("workspace/didChangeWatchedFiles %s %d", lsp.PathToURI(filepath.Clean(mainPath)), lsp.FileChanged)
		waitForLogOccurrences(t, logPath, wantWatch, 1)
	})

	t.Run("unsynced_large_target_refused_atomically_in_workspace_edit", func(t *testing.T) {
		ws := t.TempDir()
		callerPath := filepath.Join(ws, "a.go")
		modelsPath := filepath.Join(ws, "models.go")
		callerSrc := "package demo\nfunc f(x User){ _ = x.ID }\n"
		modelsSrc := "package demo\ntype User struct {\n ID int `json:\"id\"`\n}\n" + strings.Repeat("// rows 1234567890\n", 140000)
		if err := os.WriteFile(callerPath, []byte(callerSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(modelsPath, []byte(modelsSrc), 0o644); err != nil {
			t.Fatal(err)
		}

		eng, err := New(ws, "headless")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer eng.Close()

		startNavFakeLSP(t, eng, navFakeLSPConfig{
			Mode:        "rename_guard",
			PrepareName: "ID",
			RenameEdit: &lsp.WorkspaceEdit{
				Changes: map[string][]lsp.TextEdit{
					lsp.PathToURI(filepath.Clean(callerPath)): {
						{
							Range: lsp.Range{
								Start: lsp.Position{Line: 1, Character: 22},
								End:   lsp.Position{Line: 1, Character: 24},
							},
							NewText: "Code",
						},
					},
					lsp.PathToURI(filepath.Clean(modelsPath)): {
						{
							Range: lsp.Range{
								Start: lsp.Position{Line: 2, Character: 1},
								End:   lsp.Position{Line: 2, Character: 3},
							},
							NewText: "Code",
						},
					},
				},
			},
		})

		modelsDoc, err := eng.GetOrOpenDocument(modelsPath)
		if err != nil {
			t.Fatal(err)
		}
		callerDoc, err := eng.GetOrOpenDocument(callerPath)
		if err != nil {
			t.Fatal(err)
		}

		// Insert a line before `ID` in the >2 MiB target buffer without saving.
		pos := strings.Index(modelsSrc, " ID")
		modelsDoc.Buffer.Edit(editor.Edit{Start: pos, End: pos, Text: " ZZ int `json:\"zz\"`\n"})

		off := strings.Index(callerSrc, "ID")
		if files, err := eng.RenameAtOffset(context.Background(), callerDoc, off, "Code"); err == nil {
			t.Fatalf("RenameAtOffset should refuse workspace edit touching unsynced >2MiB target, got files=%v", files)
		}
		// Neither models.go nor caller a.go should have been modified.
		if !strings.Contains(modelsDoc.Buffer.Line(2), " ZZ int") {
			t.Fatalf("unsynced large target line 2 corrupted: %q", modelsDoc.Buffer.Line(2))
		}
		if callerDoc.Buffer.String() != callerSrc {
			t.Fatalf("caller a.go should remain unmodified on atomic refusal, got %q", callerDoc.Buffer.String())
		}
	})
}

func TestLSPUTF16ColConvertedToUTF8ByteCol(t *testing.T) {
	ws := t.TempDir()
	openPath := filepath.Join(ws, "open_utf8.go")
	closedPath := filepath.Join(ws, "closed_utf8.go")
	openSrc := "package demo\nfunc f(){ /*中文😀*/ value:=1\n_=value\n}\n"
	closedSrc := "package demo\n\t/*中文😀*/ type Target struct{}\n"
	if err := os.WriteFile(openPath, []byte(openSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(closedPath, []byte(closedSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(ws, "headless")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// Compute exact LSP UTF-16 start characters for `value` (open file) and `Target` (closed file with leading tab).
	openLine := "func f(){ /*中文😀*/ value:=1"
	openByteCol := strings.Index(openLine, "value")
	openUTF16Col := byteColToUTF16Units(openLine, openByteCol) // 19 (vs byte col 25!)
	if openUTF16Col == openByteCol {
		t.Fatalf("test sanity check failed: expected UTF-16 col (%d) != UTF-8 byte col (%d)", openUTF16Col, openByteCol)
	}

	closedLine := "\t/*中文😀*/ type Target struct{}"
	closedByteCol := strings.Index(closedLine, "Target")
	closedUTF16Col := byteColToUTF16Units(closedLine, closedByteCol) // preserves leading tab!
	if closedUTF16Col == closedByteCol {
		t.Fatalf("test sanity check failed: expected closed UTF-16 col (%d) != UTF-8 byte col (%d)", closedUTF16Col, closedByteCol)
	}

	startNavFakeLSP(t, eng, navFakeLSPConfig{
		Mode: "utf16_col",
		DefinitionLocs: []lsp.Location{{
			URI: lsp.PathToURI(filepath.Clean(openPath)),
			Range: lsp.Range{
				Start: lsp.Position{Line: 1, Character: openUTF16Col},
				End:   lsp.Position{Line: 1, Character: openUTF16Col + len("value")},
			},
		}},
		TypeDefLocs: []lsp.Location{{
			URI: lsp.PathToURI(filepath.Clean(closedPath)),
			Range: lsp.Range{
				Start: lsp.Position{Line: 1, Character: closedUTF16Col},
				End:   lsp.Position{Line: 1, Character: closedUTF16Col + len("Target")},
			},
		}},
	})

	openDoc, err := eng.GetOrOpenDocument(openPath)
	if err != nil {
		t.Fatal(err)
	}
	useOff := strings.LastIndex(openSrc, "value") + 1

	// Open file: DefinitionAtOffset must return 1-based UTF-8 byte column (26, matching editor.Pos{Line:1, Col:25}).
	defs, err := eng.DefinitionAtOffset(context.Background(), openDoc, useOff)
	if err != nil || len(defs) != 1 {
		t.Fatalf("DefinitionAtOffset = (%+v, %v)", defs, err)
	}
	wantOpenPos := openDoc.Buffer.Pos(strings.Index(openSrc, "value"))
	gotOpenPos := editor.Pos{Line: defs[0].Line - 1, Col: defs[0].Col - 1}
	if gotOpenPos != wantOpenPos {
		t.Fatalf("open UTF-8 LSP definition pos = %+v (Col=%d), want %+v (Col=%d)", gotOpenPos, defs[0].Col, wantOpenPos, wantOpenPos.Col+1)
	}
	if defs[0].Preview != strings.TrimSpace(openLine) {
		t.Fatalf("open preview = %q, want %q", defs[0].Preview, strings.TrimSpace(openLine))
	}

	// Closed file with leading tab + CJK + emoji: TypeDefinitionAtOffset must NOT trim leading tab
	// before converting UTF-16 -> UTF-8 byte column!
	tdefs, err := eng.TypeDefinitionAtOffset(context.Background(), openDoc, useOff)
	if err != nil || len(tdefs) != 1 {
		t.Fatalf("TypeDefinitionAtOffset = (%+v, %v)", tdefs, err)
	}
	if tdefs[0].Line != 2 || tdefs[0].Col != closedByteCol+1 {
		t.Fatalf("closed tab+UTF-8 LSP typedef = line:%d col:%d, want line:2 col:%d", tdefs[0].Line, tdefs[0].Col, closedByteCol+1)
	}
	if tdefs[0].Preview != strings.TrimSpace(closedLine) {
		t.Fatalf("closed preview = %q, want %q", tdefs[0].Preview, strings.TrimSpace(closedLine))
	}
}
