package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/theme"
)

type fakeNavTimer struct {
	delay   time.Duration
	fn      func()
	timer   *time.Timer
	stopped bool
	fired   bool
}

type fakeNavClock struct {
	mu     sync.Mutex
	timers []*fakeNavTimer
}

func (c *fakeNavClock) afterFunc(d time.Duration, fn func()) *time.Timer {
	realT := time.AfterFunc(24*time.Hour, func() {})
	ft := &fakeNavTimer{
		delay: d,
		fn:    fn,
		timer: realT,
	}
	c.mu.Lock()
	c.timers = append(c.timers, ft)
	c.mu.Unlock()
	return realT
}

func (c *fakeNavClock) latest() *fakeNavTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		return nil
	}
	return c.timers[len(c.timers)-1]
}

func (c *fakeNavClock) fire(ft *fakeNavTimer) bool {
	if ft == nil || ft.fired {
		return false
	}
	if !ft.timer.Stop() {
		ft.stopped = true
		return false
	}
	ft.fired = true
	ft.fn()
	return true
}

func (c *fakeNavClock) isStopped(ft *fakeNavTimer) bool {
	if ft == nil {
		return true
	}
	if ft.fired {
		return false
	}
	// If Stop() returns false, the timer was already stopped by production code.
	wasActive := ft.timer.Stop()
	if wasActive {
		ft.timer = time.AfterFunc(24*time.Hour, func() {})
		return false
	}
	ft.stopped = true
	return true
}

func (c *fakeNavClock) cleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ft := range c.timers {
		ft.timer.Stop()
	}
}

func newNavFastFallbackTestApp(t *testing.T, files map[string]string) (*App, string, *fakeNavClock) {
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
	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.cfg.Locale = "zh-Hans"
	prevLocale := UILocale()
	SetUILocale("zh-Hans")
	t.Cleanup(func() { SetUILocale(prevLocale) })

	clk := &fakeNavClock{}
	app.navAfterFunc = clk.afterFunc
	t.Cleanup(clk.cleanup)
	return app, ws, clk
}

func attachNavTestPostUI(t *testing.T, app *App) chan func() {
	t.Helper()
	events := make(chan func(), 128)
	app.hasLiveWindow.Store(true)
	app.winMu.Lock()
	app.testPostUIHook = func(fn func()) { events <- fn }
	app.winMu.Unlock()
	t.Cleanup(func() {
		app.stopAllTimers()
		app.hasLiveWindow.Store(false)
		app.winMu.Lock()
		app.testPostUIHook = nil
		app.winMu.Unlock()
	})
	return events
}

func waitForUI(t *testing.T, events chan func(), cond func() bool, desc string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for !cond() {
		select {
		case fn := <-events:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for UI condition: %s", desc)
		}
	}
}

func drainPendingPostUI(events chan func()) {
	for {
		select {
		case fn := <-events:
			fn()
		default:
			return
		}
	}
}

func TestNavPendingPill150msEscCancelAndStopAllTimers(t *testing.T) {
	app, ws, clk := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":  "module example.com/navpill\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc helper() {}\n\nfunc main() {\n\thelper()\n}\n",
	})
	events := attachNavTestPostUI(t, app)

	mainPath := filepath.Join(ws, "main.go")
	app.openFileTab(mainPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab")
	}
	callOff := strings.Index(tab.doc.Buffer.String(), "\thelper()") + 1

	started := make(chan struct{}, 4)
	canceled := make(chan struct{}, 4)
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
		return nil, ctx.Err()
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	// Focus editor so we also verify Esc works while the editor is focused.
	tt.ClickAt(620, 260)
	tt.Frame()
	drainPendingPostUI(events)

	anchor := popupAnchor{X: 420, TopY: 220, BottomY: 240, Valid: true}
	app.smartJumpAnchored(tab.doc, callOff, anchor)
	<-started

	// Immediately after click (< 150ms): pending pill MUST stay hidden.
	if app.navPendingVisible {
		t.Fatal("expected navPendingVisible=false before 150ms timer fires")
	}
	ft := clk.latest()
	if ft == nil || ft.delay != 150*time.Millisecond {
		t.Fatalf("expected 150ms pending timer, got %+v", ft)
	}

	// Fire 150ms timer -> postUI flips navPendingVisible=true and renders floating pill + status bar pill.
	if !clk.fire(ft) {
		t.Fatal("expected 150ms pending timer to fire")
	}
	waitForUI(t, events, func() bool { return app.navPendingVisible }, "navPendingVisible=true after 150ms timer")

	tt.Frame()
	if !tt.HasText("查找定义") && !tt.HasText("启动") && !tt.HasText("索引") {
		t.Fatalf("expected pending pill and status bar nav indicator to render; texts=%v", tt.Texts())
	}

	// Verify stage-2 phase label switches pill text to "正在查找接口实现...".
	app.navPendingPhase = engine.NavPhaseImplementations
	app.navPendingLabel = app.formatPendingNavLabel(tab.doc, engine.NavPhaseImplementations, "查找定义", "definition")
	tt.Frame()
	if !tt.HasText("正在查找接口实现...") {
		t.Fatalf("expected stage-2 implementations label on pending pill; texts=%v", tt.Texts())
	}

	// Pressing Esc cancels the in-flight navigation request and hides the pill.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.navCancel != nil || app.navPendingVisible {
		t.Fatalf("expected Esc to cancel pending nav and hide pill (cancel=%v visible=%v)", app.navCancel != nil, app.navPendingVisible)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected worker context to be canceled on Esc")
	}

	// Start a second pending nav + transient status timer and verify stopAllTimers cleans up BOTH timers.
	app.showTransientStatus("⚡ 快速 AST 跳转 · gopls 索引中")
	transientTimer := clk.latest()
	if transientTimer == nil || transientTimer.delay != 3*time.Second {
		t.Fatalf("expected 3s transient status timer, got %+v", transientTimer)
	}
	app.smartJumpAnchored(tab.doc, callOff, anchor)
	<-started
	pendingTimer2 := clk.latest()
	if pendingTimer2 == nil || pendingTimer2.delay != 150*time.Millisecond {
		t.Fatalf("expected 150ms pending timer for second request, got %+v", pendingTimer2)
	}

	app.stopAllTimers()
	if app.navCancel != nil || app.navPendingVisible || app.transientStatusMsg != "" {
		t.Fatalf("expected stopAllTimers to clear pending nav and transient status")
	}
	if !clk.isStopped(pendingTimer2) {
		t.Fatal("expected stopAllTimers to stop navPendingTimer")
	}
	if !clk.isStopped(transientTimer) {
		t.Fatal("expected stopAllTimers to stop transientStatusTimer")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected stopAllTimers to cancel in-flight worker ctx")
	}
}

func TestNavExactDedupSpanAndInvalidation(t *testing.T) {
	src := "package demo\n\nfunc run(a, b Store, x Pair) {\n\ta.Save()\n\tb.Save()\n\t_ = x.y\n}\n"
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":  "module example.com/dedup\n\ngo 1.24\n",
		"demo.go": src,
		"dest.go": "package demo\n\nfunc Save() {}\n",
	})
	events := attachNavTestPostUI(t, app)

	demoPath := filepath.Join(ws, "demo.go")
	destPath := filepath.Join(ws, "dest.go")
	app.openFileTab(demoPath)
	tab := app.currentTab()
	doc := tab.doc

	offASave1 := strings.Index(src, "a.Save()") + 2 // 'S' of first Save
	offASave2 := strings.Index(src, "a.Save()") + 4 // 'v' of same Save
	offBSave := strings.Index(src, "b.Save()") + 2  // 'S' of second Save (same name, different span!)
	offX := strings.Index(src, "x.y")               // 'x'
	offY := offX + 2                                // 'y' (only 2 bytes away from 'x'!)

	type reqRec struct {
		ctx      context.Context
		offset   int
		release  chan *engine.SmartNavResult
		canceled chan struct{}
	}
	reqsCh := make(chan *reqRec, 8)
	var callCount atomic.Int32

	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, offset int) (*engine.SmartNavResult, error) {
		callCount.Add(1)
		rec := &reqRec{
			ctx:      ctx,
			offset:   offset,
			release:  make(chan *engine.SmartNavResult, 1),
			canceled: make(chan struct{}, 1),
		}
		reqsCh <- rec
		select {
		case res := <-rec.release:
			return res, nil
		case <-ctx.Done():
			rec.canceled <- struct{}{}
			return nil, ctx.Err()
		}
	}

	// 1. Repeated click on the SAME identifier span (a.Save at 'S' then 'v') reuses in-flight request!
	a1 := popupAnchor{X: 200, TopY: 120, BottomY: 140, Valid: true}
	a2 := popupAnchor{X: 215, TopY: 120, BottomY: 140, Valid: true}
	app.smartJumpAnchored(doc, offASave1, a1)
	req1 := <-reqsCh
	seq1 := app.navSeq
	if app.navPendingVisible {
		t.Fatal("expected pill hidden before 150ms on first click")
	}

	app.smartJumpAnchored(doc, offASave2, a2)
	if callCount.Load() != 1 {
		t.Fatalf("expected repeated click on same identifier to reuse in-flight request, got %d calls", callCount.Load())
	}
	if app.navSeq != seq1 {
		t.Fatalf("expected navSeq unchanged on dedup reuse (%d vs %d)", app.navSeq, seq1)
	}
	if req1.ctx.Err() != nil {
		t.Fatalf("expected reused request ctx to remain active, got %v", req1.ctx.Err())
	}
	if !app.navPendingVisible || app.navPendingAnchor != a2 {
		t.Fatalf("expected duplicate click to reveal pill immediately and refresh anchor (visible=%v anchor=%+v)", app.navPendingVisible, app.navPendingAnchor)
	}

	// 2. Clicking b.Save() (same symbol name "Save", different span!) MUST cancel req1 and start req2.
	app.smartJumpAnchored(doc, offBSave, a1)
	req2 := <-reqsCh
	if callCount.Load() != 2 {
		t.Fatalf("expected b.Save() to launch a new request, got %d calls", callCount.Load())
	}
	select {
	case <-req1.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected clicking b.Save() to cancel in-flight a.Save() request")
	}

	// 3. Clicking x then y in x.y (only 2 bytes apart!) MUST cancel x and start y.
	app.smartJumpAnchored(doc, offX, a1)
	reqX := <-reqsCh
	select {
	case <-req2.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected clicking x to cancel b.Save()")
	}
	app.smartJumpAnchored(doc, offY, a1)
	reqY := <-reqsCh
	select {
	case <-reqX.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected clicking y in x.y to cancel x request (must not merge within 2 bytes)")
	}
	app.cancelPendingNav()
	<-reqY.canceled
	drainPendingPostUI(events)

	// 4. Switching active tab away from pending doc cancels in-flight request!
	app.smartJumpAnchored(doc, offASave1, a1)
	reqTabSwitch := <-reqsCh
	app.openFileTab(destPath)
	select {
	case <-reqTabSwitch.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected switching active tab to cancel pending nav")
	}
	app.openFileTab(demoPath)
	drainPendingPostUI(events)

	// 5. Editing the document invalidates an in-flight request AND ignores a late async callback (no jump / no history).
	lateRes := &engine.SmartNavResult{
		Symbol:     "Save",
		Direct:     &engine.LocationInfo{Path: destPath, RelPath: "dest.go", Line: 3, Col: 6},
		Source:     engine.NavSourceLSP,
		Confidence: engine.NavConfidenceExact,
	}
	app.smartJumpAnchored(doc, offASave1, a1)
	reqEdit := <-reqsCh
	historyBefore := len(app.navBack)
	doc.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "// edited\n"})
	reqEdit.release <- lateRes
	waitForUI(t, events, func() bool { return app.navCancel == nil }, "stale edit callback cleared navCancel")
	if app.activeAbs != filepath.Clean(demoPath) {
		t.Fatalf("stale callback after buffer edit must NOT navigate; activeAbs=%s", app.activeAbs)
	}
	if len(app.navBack) != historyBefore {
		t.Fatalf("stale callback after buffer edit must NOT pushHistory; before=%d after=%d", historyBefore, len(app.navBack))
	}

	// Also verify editorPane frame invalidation cancels an in-flight nav when buffer version advances.
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	app.smartJumpAnchored(doc, offASave1, a1)
	reqFrameEdit := <-reqsCh
	doc.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "// edit2\n"})
	tt.Frame()
	select {
	case <-reqFrameEdit.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected editor frame version change to cancel pending nav")
	}
	drainPendingPostUI(events)

	// 6. Closing and reopening the same file creates a new *engine.Document instance; late callback from old doc MUST be ignored!
	app.smartJumpAnchored(doc, offASave1, a1)
	reqClose := <-reqsCh
	app.closeTab(demoPath)
	select {
	case <-reqClose.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected closeTab to cancel pending nav")
	}
	drainPendingPostUI(events)

	app.openFileTab(demoPath)
	reopenedDoc := app.currentTab().doc
	if reopenedDoc == doc {
		t.Fatal("expected reopened file to have a fresh *engine.Document instance")
	}

	// Verify doc-pointer commit guard independently (same AbsPath, matching seq, different *Document instance).
	historyBeforeSwap := len(app.navBack)
	app.smartJumpAnchored(reopenedDoc, offASave1, a1)
	reqSwap := <-reqsCh
	app.tabs[reopenedDoc.AbsPath].doc = doc
	reqSwap.release <- lateRes
	waitForUI(t, events, func() bool { return app.navCancel == nil }, "stale doc-instance callback cleared navCancel")
	if app.activeAbs != filepath.Clean(demoPath) {
		t.Fatalf("stale callback for different *engine.Document instance must NOT navigate; activeAbs=%s", app.activeAbs)
	}
	if len(app.navBack) != historyBeforeSwap {
		t.Fatalf("stale callback for different *engine.Document must NOT pushHistory")
	}
}

func TestNavCandidateConfidenceNeverAutoJumpsAndASTTransientStatus(t *testing.T) {
	app, ws, clk := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":    "module example.com/cand\n\ngo 1.24\n",
		"caller.go": "package cand\n\nfunc call(s any) {\n\t_ = s\n\tTarget()\n}\n",
		"target.go": "package cand\n\nfunc Target() {}\n",
	})
	events := attachNavTestPostUI(t, app)

	callerPath := filepath.Join(ws, "caller.go")
	targetPath := filepath.Join(ws, "target.go")
	app.openFileTab(callerPath)
	tab := app.currentTab()
	doc := tab.doc
	callOff := strings.Index(doc.Buffer.String(), "Target()")

	// 1. Single-item Candidate confidence in smartJumpAnchored MUST open picker and NEVER auto-jump!
	singleCandidate := &engine.SmartNavResult{
		Symbol:         "Target",
		Direct:         &engine.LocationInfo{Path: targetPath, RelPath: "target.go", Line: 3, Col: 6, Preview: "func Target() {}"},
		Source:         engine.NavSourceAST,
		Confidence:     engine.NavConfidenceCandidate,
		FallbackReason: "indexing",
	}
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return singleCandidate, nil
	}

	anchor := popupAnchor{X: 300, TopY: 200, BottomY: 220, Valid: true}
	app.smartJumpAnchored(doc, callOff, anchor)
	waitForUI(t, events, func() bool { return app.navChoicesOpen }, "smartJumpAnchored single Candidate opens picker")

	if len(app.navChoices) != 1 {
		t.Fatalf("expected 1 choice in picker, got %d", len(app.navChoices))
	}
	if app.activeAbs != filepath.Clean(callerPath) {
		t.Fatalf("Candidate confidence must NOT auto-jump; activeAbs=%s", app.activeAbs)
	}
	if app.navChoicesSource != engine.NavSourceAST {
		t.Fatalf("expected navChoicesSource=ast, got %q", app.navChoicesSource)
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if !tt.HasText("⚡ 快速 AST 候选") {
		t.Fatalf("expected AST candidate badge in navChoicesModal header; texts=%v", tt.Texts())
	}
	app.closeNavChoices()
	drainPendingPostUI(events)

	// 2. Single-item Candidate confidence in jumpRawDefinition MUST ALSO open picker and NEVER auto-jump!
	app.navRawDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:         "Target",
			Choices:        []engine.NavChoice{{Kind: "def", Location: engine.LocationInfo{Path: targetPath, RelPath: "target.go", Line: 3, Col: 6, Preview: "func Target() {}"}}},
			Source:         engine.NavSourceAST,
			Confidence:     engine.NavConfidenceCandidate,
			FallbackReason: "large_file",
		}, nil
	}
	app.jumpRawDefinition(doc, callOff)
	waitForUI(t, events, func() bool { return app.navChoicesOpen }, "jumpRawDefinition single Candidate opens picker")
	if len(app.navChoices) != 1 {
		t.Fatalf("expected 1 choice in raw def picker, got %d", len(app.navChoices))
	}
	if app.activeAbs != filepath.Clean(callerPath) {
		t.Fatalf("jumpRawDefinition Candidate confidence must NOT auto-jump; activeAbs=%s", app.activeAbs)
	}
	app.closeNavChoices()
	drainPendingPostUI(events)

	// 3. StopReason propagates cleanly to statusMsg & transientStatusMsg when no target found.
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:     "Target",
			Source:     engine.NavSourceAST,
			StopReason: "未保存大文件本地扫描未命中",
		}, nil
	}
	app.smartJumpAnchored(doc, callOff, anchor)
	waitForUI(t, events, func() bool { return app.transientStatusMsg == "未保存大文件本地扫描未命中" }, "StopReason sets transientStatusMsg")
	if app.statusMsg != "未保存大文件本地扫描未命中" {
		t.Fatalf("expected statusMsg to equal StopReason, got %q", app.statusMsg)
	}

	// 4. NavSourceAST Exact jump jumps directly, shows transientStatusMsg in status bar, and clears after 3s timer!
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:         "Target",
			Direct:         &engine.LocationInfo{Path: targetPath, RelPath: "target.go", Line: 3, Col: 6},
			Source:         engine.NavSourceAST,
			Confidence:     engine.NavConfidenceExact,
			FallbackReason: "indexing",
		}, nil
	}
	app.smartJumpAnchored(doc, callOff, anchor)
	waitForUI(t, events, func() bool { return app.activeAbs == filepath.Clean(targetPath) }, "Exact AST jump navigates to target.go")

	if !strings.Contains(app.transientStatusMsg, "⚡ 快速 AST 跳转") || !strings.Contains(app.transientStatusMsg, "gopls 索引中") {
		t.Fatalf("expected AST indexing transientStatusMsg, got %q", app.transientStatusMsg)
	}
	tt.Frame()
	if !tt.HasText("⚡ 快速 AST 跳转") {
		t.Fatalf("expected status bar to render transient AST status pill; texts=%v", tt.Texts())
	}

	ft3s := clk.latest()
	if ft3s == nil || ft3s.delay != 3*time.Second {
		t.Fatalf("expected 3s transient status clear timer, got %+v", ft3s)
	}
	if !clk.fire(ft3s) {
		t.Fatal("expected 3s transient timer to fire")
	}
	waitForUI(t, events, func() bool { return app.transientStatusMsg == "" }, "transientStatusMsg cleared after 3s timer")

	// 5. Verify largeFileBanner mentions fast local jump for Cmd+Click.
	p := theme.Resolve(theme.Dark, true)
	bannerTT := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			app.largeFileBanner(c, p, tab)
		})
	}, 700, 80)
	bannerTT.Frame()
	if !bannerTT.HasText("Cmd+Click 使用本地快速跳转") {
		t.Fatalf("expected largeFileBanner copy to mention Cmd+Click fast local jump; texts=%v", bannerTT.Texts())
	}
}

func TestNavASTSelfDeclarationTestEntryRespectsGutterRunner(t *testing.T) {
	testSrc := "package demo\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {}\n"
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":      "module example.com/selftest\n\ngo 1.24\n",
		"big_test.go": testSrc,
	})
	events := attachNavTestPostUI(t, app)

	testPath := filepath.Join(ws, "big_test.go")
	app.openFileTab(testPath)
	tab := app.currentTab()
	doc := tab.doc
	testOff := strings.Index(testSrc, "TestBig")

	// Pre-populate outline synchronously (matching rendered editor tab with ▶ gutter icon).
	tab.outline = []engine.SymbolEntry{{Name: "TestBig", Kind: "fn", StartLine: 5, EndLine: 5}}
	tab.outlineVersion = doc.Buffer.Version()
	tab.outlineLoaded = true

	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:            "TestBig",
			IsSelfDeclaration: true,
			Source:            engine.NavSourceAST,
			Confidence:        engine.NavConfidenceExact,
			FallbackReason:    "large_file",
		}, nil
	}

	// Case 1: TestCodeLens enabled -> gutter ▶ exists -> hint guides user to gutter ▶, does NOT open Find Usages.
	app.cfg.TestCodeLens = true
	app.smartJumpAnchored(doc, testOff, popupAnchor{X: 240, TopY: 160, BottomY: 180, Valid: true})
	waitForUI(t, events, func() bool { return strings.Contains(app.transientStatusMsg, "▶") }, "gutter ▶ guidance status")
	if app.usagesOpen {
		t.Fatal("AST self-decl on TestBig must NOT open empty spinning Find Usages")
	}

	// Case 2: TestCodeLens disabled -> no gutter ▶ rendered -> neutral declaration hint (no ▶ claim).
	app.cfg.TestCodeLens = false
	app.smartJumpAnchored(doc, testOff, popupAnchor{X: 240, TopY: 160, BottomY: 180, Valid: true})
	waitForUI(t, events, func() bool {
		return !strings.Contains(app.transientStatusMsg, "▶") && strings.Contains(app.transientStatusMsg, "TestBig")
	}, "neutral test declaration status")
	if app.usagesOpen {
		t.Fatal("AST self-decl on TestBig must NOT open Find Usages when TestCodeLens=false")
	}
}

func TestQuickDefReadsUnsavedOpenBufferAndCandidateHandling(t *testing.T) {
	diskTarget := "package peek\n\n// DISK_VERSION_OLD\nfunc Helper() int {\n\treturn 1\n}\n"
	callerSrc := "package peek\n\nfunc main() {\n\t_ = Helper()\n}\n"
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":    "module example.com/peek\n\ngo 1.24\n",
		"caller.go": callerSrc,
		"helper.go": diskTarget,
	})

	callerPath := filepath.Join(ws, "caller.go")
	helperPath := filepath.Join(ws, "helper.go")
	app.openFileTab(helperPath)
	helperTab := app.currentTab()
	// Make an UNSAVED in-memory edit to helper.go!
	helperTab.doc.Buffer.Edit(editor.Edit{
		Start: 0,
		End:   helperTab.doc.Buffer.Len(),
		Text:  "package peek\n\n// UNSAVED_MEMORY_LIVE\nfunc Helper() int {\n\treturn 42\n}\n",
	})

	app.openFileTab(callerPath)
	callerTab := app.currentTab()
	callOff := strings.Index(callerSrc, "Helper()")

	// 1. readPeekSnippet prefers live open in-memory buffer over stale disk content.
	lines := app.readPeekSnippet(helperPath, 3, 4)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "UNSAVED_MEMORY_LIVE") || strings.Contains(joined, "DISK_VERSION_OLD") {
		t.Fatalf("expected app.readPeekSnippet to read unsaved open buffer, got:\n%s", joined)
	}

	// 2. openQuickDefinitionPeek with single Candidate shows unsaved buffer lines + (⚡ AST 候选) title suffix.
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:     "Helper",
			Direct:     &engine.LocationInfo{Path: helperPath, RelPath: "helper.go", Line: 3, Col: 1},
			Source:     engine.NavSourceAST,
			Confidence: engine.NavConfidenceCandidate,
		}, nil
	}
	app.openQuickDefinitionPeek(callerTab.doc, callOff)
	if !app.peekDefOpen {
		t.Fatal("expected quick definition peek open for single candidate")
	}
	if !strings.Contains(app.peekDefTitle, "(⚡ AST 候选)") {
		t.Fatalf("expected single candidate peek title suffix '(⚡ AST 候选)', got %q", app.peekDefTitle)
	}
	peekJoined := strings.Join(app.peekDefLines, "\n")
	if !strings.Contains(peekJoined, "UNSAVED_MEMORY_LIVE") || !strings.Contains(peekJoined, "return 42") {
		t.Fatalf("expected openQuickDefinitionPeek to preview unsaved open buffer, got:\n%s", peekJoined)
	}

	// 3. openQuickDefinitionPeek with multiple Candidates closes peek and opens navChoices picker.
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:     "Helper",
			Source:     engine.NavSourceAST,
			Confidence: engine.NavConfidenceCandidate,
			Choices: []engine.NavChoice{
				{Kind: "def", Location: engine.LocationInfo{Path: helperPath, RelPath: "helper.go", Line: 4, Col: 6}},
				{Kind: "def", Location: engine.LocationInfo{Path: callerPath, RelPath: "caller.go", Line: 3, Col: 6}},
			},
		}, nil
	}
	app.openQuickDefinitionPeek(callerTab.doc, callOff)
	if app.peekDefOpen {
		t.Fatal("expected multi-candidate quick def to close peek modal")
	}
	if !app.navChoicesOpen || len(app.navChoices) != 2 || app.navChoicesSource != engine.NavSourceAST {
		t.Fatalf("expected multi-candidate quick def to open navChoices picker, open=%v len=%d src=%q",
			app.navChoicesOpen, len(app.navChoices), app.navChoicesSource)
	}
	app.closeNavChoices()

	// 4. openQuickDefinitionPeek propagates StopReason cleanly when target is nil.
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		return &engine.SmartNavResult{
			Symbol:     "Helper",
			Source:     engine.NavSourceAST,
			StopReason: "未保存大文件本地未命中定义",
		}, nil
	}
	app.openQuickDefinitionPeek(callerTab.doc, callOff)
	if app.peekDefErr != "未保存大文件本地未命中定义" {
		t.Fatalf("expected StopReason in peekDefErr, got %q", app.peekDefErr)
	}

	// 5. Async openQuickDefinitionPeek discards stale result if source document was edited while in flight.
	events := attachNavTestPostUI(t, app)
	release := make(chan struct{})
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
		<-release
		return &engine.SmartNavResult{
			Symbol:     "Helper",
			Direct:     &engine.LocationInfo{Path: helperPath, RelPath: "helper.go", Line: 4, Col: 6},
			Source:     engine.NavSourceLSP,
			Confidence: engine.NavConfidenceExact,
		}, nil
	}
	app.openQuickDefinitionPeek(callerTab.doc, callOff)
	callerTab.doc.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "// mutated\n"})
	close(release)
	waitForUI(t, events, func() bool { return !app.peekDefLoading && !app.peekDefOpen }, "stale async peek discarded")
	if app.peekDefPath != "" {
		t.Fatalf("expected stale async peek path empty, got %q", app.peekDefPath)
	}
}

func TestCmdClickOnGoTestFileTriggersNavigationCleanly(t *testing.T) {
	testSrc := "package calc\n\nimport \"testing\"\n\nfunc TestCalc(t *testing.T) {\n\tcompute()\n}\n"
	implSrc := "package calc\n\nfunc compute() int {\n\treturn 7\n}\n"
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":       "module example.com/calc\n\ngo 1.24\n",
		"calc_test.go": testSrc,
		"calc.go":      implSrc,
	})
	events := attachNavTestPostUI(t, app)

	testPath := filepath.Join(ws, "calc_test.go")
	implPath := filepath.Join(ws, "calc.go")
	app.openFileTab(testPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab for calc_test.go")
	}

	var gotOffset atomic.Int64
	gotOffset.Store(-1)
	app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, offset int) (*engine.SmartNavResult, error) {
		gotOffset.Store(int64(offset))
		return &engine.SmartNavResult{
			Symbol:         "compute",
			Direct:         &engine.LocationInfo{Path: implPath, RelPath: "calc.go", Line: 3, Col: 6},
			Source:         engine.NavSourceAST,
			Confidence:     engine.NavConfidenceExact,
			FallbackReason: "large_file",
		}, nil
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	drainPendingPostUI(events)

	// Locate the screen position of `compute()` inside the editor so Cmd+Click lands accurately on the identifier.
	callOff := strings.Index(testSrc, "compute()") + 2
	clickX, clickY := float32(420), float32(180)
	if r, ok := tab.editor.Rect(callOff); ok && app.lastEditorRect.W > 0 {
		clickX = app.lastEditorRect.X + r.X + 4
		clickY = app.lastEditorRect.Y + r.Y + r.H*0.5
	}

	tt.Move(clickX, clickY)
	tt.HoldModifiers(ui.Cmd)
	tt.Frame()
	tt.ClickAtWith(ui.Cmd, clickX, clickY)
	tt.Frame()
	tt.HoldModifiers(0)

	waitForUI(t, events, func() bool { return app.activeAbs == filepath.Clean(implPath) }, "Cmd+Click navigates to calc.go")

	if gotOffset.Load() < 0 {
		t.Fatal("expected Cmd+Click on calc_test.go to invoke smartJumpAnchored")
	}
	if !strings.Contains(app.transientStatusMsg, "⚡ 本地快速跳转 · 大文件") {
		t.Fatalf("expected large-file AST transient hint, got %q", app.transientStatusMsg)
	}
}

// TestEndToEndRealASTNavOnUnsavedHugeTestFileAndCmdClick exercises the real
// UI -> Engine -> go_ast_nav pipeline with zero mocks (navSmartDefFn == nil):
//  1. Real Cmd+Click on calc_test.go without gopls jumps to calc.go:3 via local AST.
//  2. Unsaved edit changing helper() -> second() at the tail of a >2 MiB TestBig
//     jumps directly to func second() (never stale helper()) and sets transient hint.
func TestEndToEndRealASTNavOnUnsavedHugeTestFileAndCmdClick(t *testing.T) {
	// 1. Real Cmd+Click via MyGo tester on a normal *_test.go without gopls.
	testSrc := "package calc\n\nimport \"testing\"\n\nfunc TestCalc(t *testing.T) {\n\tcompute()\n}\n"
	implSrc := "package calc\n\nfunc compute() int {\n\treturn 7\n}\n"
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"go.mod":       "module example.com/calc\n\ngo 1.24\n",
		"calc_test.go": testSrc,
		"calc.go":      implSrc,
	})
	events := attachNavTestPostUI(t, app)

	testPath := filepath.Join(ws, "calc_test.go")
	implPath := filepath.Join(ws, "calc.go")
	app.openFileTab(testPath)
	tab := app.currentTab()
	if tab == nil {
		t.Fatal("expected active tab for calc_test.go")
	}

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	drainPendingPostUI(events)

	callOff := strings.Index(testSrc, "compute()") + 2
	r, ok := tab.editor.Rect(callOff)
	if !ok || app.lastEditorRect.W <= 0 {
		t.Fatalf("expected editor rect for compute() offset %d", callOff)
	}
	clickX := app.lastEditorRect.X + r.X + 4
	clickY := app.lastEditorRect.Y + r.Y + r.H*0.5

	tt.Move(clickX, clickY)
	tt.HoldModifiers(ui.Cmd)
	tt.Frame()
	tt.ClickAtWith(ui.Cmd, clickX, clickY)
	tt.Frame()
	tt.HoldModifiers(0)

	waitForUI(t, events, func() bool { return app.activeAbs == filepath.Clean(implPath) }, "real Cmd+Click AST jump to calc.go")
	if gotLine := app.currentTab().editor.CursorPos().Line + 1; gotLine != 3 {
		t.Fatalf("expected real AST jump to calc.go:3, got line %d", gotLine)
	}

	// 2. >2 MiB TestBig with an unsaved in-memory edit helper() -> second() at the very end.
	var big strings.Builder
	big.WriteString("package calc\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {\n\trows := []string{\n")
	rowLine := "\t\t\"padding_table_row_for_large_unit_test_file_1234567890\",\n"
	for big.Len() < engine.MaxLSPFileBytes+128*1024 {
		big.WriteString(rowLine)
	}
	big.WriteString("\t}\n\t_ = rows\n\thelper()\n}\n")

	sampleSrc := "package calc\n\nfunc helper() {}\nfunc second() {}\n"
	bigTestPath := filepath.Join(ws, "big_test.go")
	samplePath := filepath.Join(ws, "sample.go")
	if err := os.WriteFile(samplePath, []byte(sampleSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigTestPath, []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	app.openFileTab(bigTestPath)
	bigTab := app.currentTab()
	if bigTab == nil || !bigTab.doc.IsLargeFile() {
		t.Fatalf("expected big_test.go to be flagged LargeFile (>2 MiB)")
	}
	helperOff := strings.LastIndex(big.String(), "helper()")
	if helperOff < engine.MaxLSPFileBytes {
		t.Fatalf("expected helper() past 2 MiB, got offset %d", helperOff)
	}
	// Replace helper -> second in memory WITHOUT saving to disk.
	bigTab.doc.Buffer.Edit(editor.Edit{Start: helperOff, End: helperOff + len("helper"), Text: "second"})
	if !bigTab.doc.Buffer.Modified() {
		t.Fatal("expected big_test.go buffer to be modified")
	}

	app.smartJumpAnchored(bigTab.doc, helperOff+2, popupAnchor{X: 300, TopY: 200, BottomY: 220, Valid: true})
	waitForUI(t, events, func() bool { return app.activeAbs == filepath.Clean(samplePath) }, "unsaved >2MiB AST jump to sample.go")
	if gotLine := app.currentTab().editor.CursorPos().Line + 1; gotLine != 4 {
		t.Fatalf("expected unsaved huge_test.go jump to func second() at sample.go:4, got line %d", gotLine)
	}
	if !strings.Contains(app.transientStatusMsg, "⚡ 本地快速跳转 · 大文件") {
		t.Fatalf("expected large-file transient status hint, got %q", app.transientStatusMsg)
	}
}

func TestNavPendingPillClampedAtRightEdgeAndClickable(t *testing.T) {
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"a.go": "package demo\n",
	})
	attachNavTestPostUI(t, app)
	app.openFileTab(filepath.Join(ws, "a.go"))
	d := app.currentTab().doc

	longLabel := strings.Repeat("Loading packages and dependencies / ", 6)
	cancelLabel := app.tr("取消跳转 (Esc)", "Cancel navigation (Esc)")

	for _, x := range []float32{100, 985} {
		tt := ui.NewTester(app.view, 1000, 650)
		tt.Frame()

		key, _ := makeNavRequestKey("smart", d, 1)
		ctx, _, _, _ := app.beginNavRequestKeyed(key, popupAnchor{X: x, TopY: 230, BottomY: 245, Valid: true}, "查找定义", "definition")
		app.navPendingVisible = true
		app.navPendingLabel = longLabel
		tt.Frame()
		tt.Advance(250 * time.Millisecond)

		r, ok := tt.Find(cancelLabel)
		t.Logf("anchor=%v found=%v rect=%+v", x, ok, r)
		if !ok {
			t.Fatalf("anchor=%v: expected cancel button %q to be rendered", x, cancelLabel)
		}
		if r.W <= 0 || r.H <= 0 || r.X < 0 || r.X+r.W > 1000 || r.Y < 0 || r.Y+r.H > 650 {
			t.Fatalf("anchor=%v: cancel button rect out of window bounds: %+v", x, r)
		}
		if err := tt.Click(cancelLabel); err != nil {
			t.Fatalf("anchor=%v: Click(%q) failed (rect=%+v): %v", x, cancelLabel, r, err)
		}
		tt.Frame()
		if app.navCancel != nil || app.navPendingVisible {
			t.Fatalf("anchor=%v: expected click to cancel nav request (cancel=%v visible=%v)", x, app.navCancel != nil, app.navPendingVisible)
		}
		if ctx.Err() != context.Canceled {
			t.Fatalf("anchor=%v: expected canceled context after clicking cancel button, got %v", x, ctx.Err())
		}
	}
}

func TestNavPendingPhaseASTFallbackRevertsToDefinition(t *testing.T) {
	app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
		"a.go": "package demo\nfunc main() { helper() }\n",
	})
	attachNavTestPostUI(t, app)
	app.openFileTab(filepath.Join(ws, "a.go"))
	d := app.currentTab().doc

	key, _ := makeNavRequestKey("smart", d, 1)
	_, _, _, _ = app.beginNavRequestKeyed(key, popupAnchor{X: 200, TopY: 160, BottomY: 180, Valid: true}, "查找定义", "definition")
	defer app.cancelPendingNav()

	// Transition into AST fallback phase.
	app.navPendingPhase = engine.NavPhaseASTFallback
	app.navPendingLabel = app.formatPendingNavLabel(d, engine.NavPhaseASTFallback, "查找定义", "definition")
	if got := app.livePendingNavLabel(); got != "正在快速 AST 查找..." {
		t.Fatalf("expected zh AST fallback label, got %q", got)
	}

	// Verify English locale wording as well.
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	SetUILocale("en")
	if got := app.formatPendingNavLabel(d, engine.NavPhaseASTFallback, "查找定义", "definition"); got != "Fast AST lookup..." {
		t.Fatalf("expected en AST fallback label, got %q", got)
	}
	SetUILocale("zh-Hans")

	// Transition back to NavPhaseDefinition when AST fallback misses and waits on LSP.
	app.navPendingPhase = engine.NavPhaseDefinition
	app.navPendingLabel = app.formatPendingNavLabel(d, engine.NavPhaseDefinition, "查找定义", "definition")
	reverted := app.livePendingNavLabel()
	if strings.Contains(reverted, "AST") || reverted == "" {
		t.Fatalf("expected pending label to revert cleanly to normal LSP waiting label, got %q", reverted)
	}
}

func TestQuickDefPeekCancelAndDedup(t *testing.T) {
	for _, action := range []string{"escape", "switch", "close", "edit", "repeat"} {
		t.Run(action, func(t *testing.T) {
			src := "package demo\nfunc f(){ helper() }\n"
			app, ws, _ := newNavFastFallbackTestApp(t, map[string]string{
				"a.go": src,
				"b.go": "package demo\nfunc helper(){}\n",
			})
			events := attachNavTestPostUI(t, app)
			p := filepath.Join(ws, "a.go")
			b := filepath.Join(ws, "b.go")
			app.openFileTab(p)
			d := app.currentTab().doc

			started := make(chan context.Context, 3)
			release := make(chan struct{})
			var calls atomic.Int32
			app.navSmartDefFn = func(ctx context.Context, _ *engine.Engine, _ *engine.Document, _ int) (*engine.SmartNavResult, error) {
				calls.Add(1)
				started <- ctx
				select {
				case <-release:
				case <-ctx.Done():
					// Even if a provider returns late candidates instead of ctx.Err(),
					// the UI guard MUST still discard them after cancellation.
					return &engine.SmartNavResult{
						Confidence: engine.NavConfidenceCandidate,
						Source:     engine.NavSourceAST,
						Symbol:     "helper",
						Choices: []engine.NavChoice{
							{Location: engine.LocationInfo{Path: p, RelPath: "a.go", Line: 1}},
							{Location: engine.LocationInfo{Path: b, RelPath: "b.go", Line: 2}},
						},
					}, nil
				}
				return &engine.SmartNavResult{
					Confidence: engine.NavConfidenceCandidate,
					Source:     engine.NavSourceAST,
					Symbol:     "helper",
					Choices: []engine.NavChoice{
						{Location: engine.LocationInfo{Path: p, RelPath: "a.go", Line: 1}},
						{Location: engine.LocationInfo{Path: b, RelPath: "b.go", Line: 2}},
					},
				}, nil
			}

			tt := ui.NewTester(app.view, 1280, 820)
			tt.Frame()
			off := strings.Index(src, "helper")
			app.openQuickDefinitionPeek(d, off)
			ctx := <-started
			tt.Frame()
			tt.Advance(time.Second)
			drainPendingPostUI(events)

			switch action {
			case "escape":
				tt.Key(0, ui.KeyEscape)
			case "close":
				app.closeTab(p)
			case "switch":
				app.openFileTab(b)
			case "edit":
				d.Buffer.Edit(editor.Edit{Start: 0, End: 0, Text: "\n"})
			case "repeat":
				app.openQuickDefinitionPeek(d, off+1)
			}
			tt.Frame()
			beforeErr := ctx.Err()
			close(release)
			if action == "repeat" {
				waitForUI(t, events, func() bool { return !app.peekDefLoading }, "reused peek completion")
				if beforeErr != nil {
					t.Fatalf("repeat: expected in-flight ctx to stay active, got %v", beforeErr)
				}
				if app.peekDefSeq != 1 {
					t.Fatalf("repeat: expected peekDefSeq=1 (reused), got %d", app.peekDefSeq)
				}
				if calls.Load() != 1 {
					t.Fatalf("repeat: expected single navSmartDefFn invocation, got %d", calls.Load())
				}
				if !app.navChoicesOpen || len(app.navChoices) != 2 {
					t.Fatalf("repeat: expected reused peek to deliver multi-candidate choices (open=%v len=%d)", app.navChoicesOpen, len(app.navChoices))
				}
				return
			}

			// Ensure the worker's late postUI callback actually runs on the UI thread and is discarded.
			select {
			case fn := <-events:
				fn()
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: timed out waiting for late peek postUI callback", action)
			}
			drainPendingPostUI(events)

			if beforeErr != context.Canceled {
				t.Fatalf("%s: expected ctx.Err()==context.Canceled, got %v", action, beforeErr)
			}
			if app.peekDefOpen || app.peekDefLoading || app.peekDefCancel != nil {
				t.Fatalf("%s: expected peek state cleared (open=%v loading=%v cancel=%v)", action, app.peekDefOpen, app.peekDefLoading, app.peekDefCancel != nil)
			}
			if app.navChoicesOpen {
				t.Fatalf("%s: late canceled peek callback must NOT open navChoices", action)
			}
		})
	}
}
