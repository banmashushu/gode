package ui

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
)

func r21WaitNotRunning(t *testing.T, mgr *ai.Manager, sid string) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(sid) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for session %s to stop running", sid)
}

func r21DrainUI(q chan func()) {
	for {
		select {
		case fn := <-q:
			if fn != nil {
				fn()
			}
		default:
			return
		}
	}
}

func r21NewPeerApp(t *testing.T, a *App, sid string) *App {
	t.Helper()
	eng, err := engine.New(a.eng.RootDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	eng.SetAutoStartLSP(false)
	b := NewApp(eng, "", a.cfgPath)
	r15TestUIQueue(t, b)
	t.Cleanup(func() {
		b.stopAllTimers()
		b.cleanupPerAppCaches()
		b.closePlugins()
		b.ai.mgr.Close()
		_ = eng.Close()
	})
	b.ai.mgr.GetRuntime(a.eng.RootDir(), sid)
	b.selectAIConversation(sid)
	return b
}

func r21SeedTwoBackends(t *testing.T, a *App, r *r17RouteRecorder) (*ai.OpenAICompatBackend, *ai.OpenAICompatBackend, string) {
	t.Helper()
	from := r.register(a, "from", "a")
	to := r.register(a, "to", "b")
	a.cfg.AI.Presets = []config.AIProviderPreset{from.Preset, to.Preset}
	a.cfg.AI.DefaultBackend = from.ID()
	ws := a.eng.RootDir()
	sess := ai.NewDraftSession(ws, from.ID(), from.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
	sess.Messages = []ai.Message{
		{ID: "u0", Role: "user", Text: "seed", Done: true},
		{ID: "a0", Role: "assistant", Text: "ok", Done: true},
	}
	if err := a.ai.mgr.Store().Save(sess); err != nil {
		t.Fatal(err)
	}
	a.ai.mgr.GetRuntime(ws, sess.ID)
	a.selectAIConversation(sess.ID)
	return from, to, sess.ID
}

// TestR21UIStopReservedSteerPreservesOriginAndOrder verifies R21 P1-1 end-to-end:
//   - Stop / Abort reclamation preserves each QueuedItem's frozen Origin & Seq
//     (never reconstructing origin from a drifted session after model/backend/
//     instance change).
//   - Stopping after reserving a steered prompt + queuing a newer follow-up
//     restores them in strict ascending Seq order (older reserved item FIRST).
//   - Drifted reserved items with image attachments are quarantined and NEVER
//     leak image bytes into the next request.
func TestR21UIStopReservedSteerPreservesOriginAndOrder(t *testing.T) {
	for _, tc := range []string{"stable", "normal-stop", "double", "model", "replace", "switch", "cycle", "switch-before"} {
		t.Run(tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			m := a.ai.mgr
			from, to, id := r21SeedTwoBackends(t, a, r)

			var realImageTag string
			var calls atomic.Int32
			var bodyOld, fileOld atomic.Bool
			release := make(chan struct{})
			from.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(r.entered)
					select {
					case <-release:
					case <-r.stop:
						return nil, os.ErrClosed
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				} else {
					buf, _ := io.ReadAll(req.Body)
					bodyOld.Store(bytes.Contains(buf, []byte("turn21-drain-question")))
					fileOld.Store(realImageTag != "" && bytes.Contains(buf, []byte("data:image/png;base64,"+realImageTag)))
				}
				return p0SSEResponse(`{"choices":[{"delta":{"content":"complete"},"finish_reason":"stop"}]}`), nil
			})

			a.ai.input = "initial"
			a.submitAIComposer()
			select {
			case <-r.entered:
			case <-time.After(6 * time.Second):
				t.Fatal("first request never entered transport")
			}

			// Create a real uncompressed PNG so steer encoding gives a realistic preparation window.
			file := filepath.Join(t.TempDir(), "fixture.png")
			img := image.NewNRGBA(image.Rect(0, 0, 1536, 1024))
			for i := range img.Pix {
				img.Pix[i] = byte(i*23 + 7)
			}
			var bb bytes.Buffer
			enc := png.Encoder{CompressionLevel: png.NoCompression}
			if err := enc.Encode(&bb, img); err != nil {
				t.Fatal(err)
			}
			realImageTag = base64.StdEncoding.EncodeToString(bb.Bytes()[:96])
			if err := os.WriteFile(file, bb.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}

			a.ai.input = "turn21-drain-question"
			a.ai.attachments = []ai.ContextAttachment{{Kind: "image", ImagePath: file, Label: "local-image", MimeType: "image/png"}}
			a.submitAIComposer()
			if len(m.QueuedPrompts(id)) != 1 {
				t.Fatalf("expected 1 queued prompt, got %d (input=%q status=%q)", len(m.QueuedPrompts(id)), a.ai.input, a.statusMsg)
			}

			next := to
			if tc == "switch-before" {
				r16ClickBackendOptionRow(t, a, id, next, "to", "model-two")
				a.stopAITurnPreservingQueue(id)
			}
			close(release)
			for end := time.Now().Add(5 * time.Second); len(m.QueuedPrompts(id)) > 0 && time.Now().Before(end); {
				runtime.Gosched()
			}
			if tc == "double" {
				a.ai.input = "extra-item"
				a.submitAIComposer()
			}
			if tc == "stable" {
				r21WaitNotRunning(t, m, id)
				r21DrainUI(q)
				if !bodyOld.Load() || !fileOld.Load() {
					t.Fatalf("stable control failed: bodyOld=%v fileOld=%v", bodyOld.Load(), fileOld.Load())
				}
				return
			}

			switch tc {
			case "switch-before", "normal-stop", "double":
			case "model":
				if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.Model = "another" }); err != nil {
					t.Fatal(err)
				}
			case "replace":
				next = r.register(a, from.ID(), "new")
			case "switch":
				r16ClickBackendOptionRow(t, a, id, next, "to", "model-two")
			case "cycle":
				r16ClickBackendOptionRow(t, a, id, next, "to", "model-two")
				r16ClickBackendOptionRow(t, a, id, from, "from", "model-two")
			}

			if tc != "switch-before" {
				a.stopAITurnPreservingQueue(id)
			}
			r21WaitNotRunning(t, m, id)
			r21DrainUI(q)

			if tc == "normal-stop" || tc == "double" {
				pend := m.PendingReconfirmEntries(id)
				restored := a.ai.input
				if !bodyOld.Load() && !strings.Contains(restored, "turn21-drain-question") && len(pend) == 0 {
					t.Fatalf("%s: lost reserved prompt (restored=%q pending=%d)", tc, restored, len(pend))
				}
				if tc == "double" && strings.HasPrefix(restored, "extra-item") && strings.Contains(restored, "turn21-drain-question") {
					t.Fatalf("double: newer queued item preceded older reserved item: %q", restored)
				}
				return
			}

			if tc == "model" || tc == "cycle" {
				next = from
			}
			pend := m.PendingReconfirmEntries(id)
			var leaked, submitted atomic.Bool
			next.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				v, _ := io.ReadAll(req.Body)
				leaked.Store(bytes.Contains(v, []byte(realImageTag)))
				submitted.Store(true)
				return p0SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			})
			a.ai.input = "independent-21"
			a.submitAIComposer()
			r21WaitNotRunning(t, m, id)
			r21DrainUI(q)

			if !submitted.Load() {
				t.Fatalf("%s: next request was not submitted", tc)
			}
			if !bodyOld.Load() && (leaked.Load() || len(pend) != 1) {
				t.Fatalf("%s: reserved item not isolated (leaked=%v pending=%d restored=%q keptAtts=%d)",
					tc, leaked.Load(), len(pend), a.ai.input, len(a.ai.attachments))
			}
		})
	}

	t.Run("async-cancel-items-drift-preserves-frozen-origin", func(t *testing.T) {
		a, _ := newPlanATestApp(t)
		q := r15TestUIQueue(t, a)
		r := newR17RouteRecorder(t)
		m := a.ai.mgr
		from, _, id := r21SeedTwoBackends(t, a, r)

		snap, ok := m.SessionSnapshot(id)
		if !ok {
			t.Fatal("missing session")
		}
		frozenOrigin := ai.QueuedItemOrigin{
			Captured:             true,
			SessionID:            id,
			SessionEpoch:         m.SessionEpoch(id),
			BackendID:            from.ID(),
			BackendKind:          from.Kind(),
			BackendInst:          from,
			BackendGen:           1,
			Model:                snap.Model,
			ContextEpoch:         snap.ContextEpoch,
			ContextEpochCaptured: true,
			Workdir:              snap.WorkspaceRoot,
			ScopeRoot:            snap.ScopeRoot,
			FollowActiveFile:     snap.FollowActiveFile,
			ScopeEpoch:           snap.ScopeEpoch,
		}

		// Drift model BEFORE the structured async pre-backend cancel callback runs.
		if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.Model = "drifted-model" }); err != nil {
			t.Fatal(err)
		}
		att := ai.ContextAttachment{Kind: "file", Path: "secret.txt", Content: "stale-secret-payload"}
		a.handleAsyncPreBackendCancelItems(m, id, []ai.QueuedItem{
			{
				Prompt: ai.QueuedPrompt{ID: "q-frozen-1", Text: "frozen-origin-msg", Attachments: []ai.ContextAttachment{att}},
				Seq:    1,
				Origin: frozenOrigin,
			},
		}, nil)
		r21DrainUI(q)

		if a.ai.input != "" || len(a.ai.attachments) != 0 {
			t.Fatalf("drifted structured item leaked into composer: input=%q atts=%+v", a.ai.input, a.ai.attachments)
		}
		pend := m.PendingReconfirmEntries(id)
		if len(pend) != 1 || pend[0].Text != "frozen-origin-msg" || len(pend[0].Attachments) != 1 {
			t.Fatalf("expected 1 quarantined entry with attachment, got %+v", pend)
		}
	})
}

// TestR21UIScopeChangeInvalidatesWaitingCategoryGrant verifies R21 P0-3 end-to-end:
// changing or cycling ScopeRoot or toggling FollowActiveFile (locally or from a
// peer window) while an approval card is waiting invalidates reusable session
// grants (Allow Session cannot create a grant), while benign metadata like Pin
// preserves grants and one-shot Allow Once remains resolvable under re-validation.
func TestR21UIScopeChangeInvalidatesWaitingCategoryGrant(t *testing.T) {
	cases := []string{
		"stable",
		"pin",
		"waiting-scope",
		"waiting-scope-cycle",
		"waiting-follow",
		"waiting-foreign-scope-cycle",
		"waiting-scope-once",
		"waiting-foreign-route",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			m := a.ai.mgr
			_, _, id := r21SeedTwoBackends(t, a, r)

			peer := filepath.Join(t.TempDir(), "sibling")
			r15TestInitRepo(t, peer)
			second, _, err := a.eng.AddWorkspaceRoot(peer)
			if err != nil {
				t.Fatal(err)
			}
			thirdDir := filepath.Join(t.TempDir(), "third")
			r15TestInitRepo(t, thirdDir)
			third, _, err := a.eng.AddWorkspaceRoot(thirdDir)
			if err != nil {
				t.Fatal(err)
			}
			first := a.eng.WorkspaceRoots()[0]
			for _, f := range []string{"first.txt", "second.txt"} {
				if err := os.WriteFile(filepath.Join(peer, f), []byte("old\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.UpdateSessionErr(id, func(x *ai.Session) {
				x.ScopeRoot = first.Name
				x.Approval = ai.ApprovalReview
			}); err != nil {
				t.Fatal(err)
			}

			var round, firstCalls, secondCalls atomic.Int32
			makeEditBackend := func(bid string) *ai.OpenAICompatBackend {
				b := r15TestRegisterEditBackend(a, bid, "old", "edited-"+bid)
				b.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					secondTurn := round.Load() == 2
					var step int32
					if secondTurn {
						step = secondCalls.Add(1)
					} else {
						step = firstCalls.Add(1)
					}
					if step == 1 {
						file := "first.txt"
						if secondTurn {
							file = "second.txt"
						}
						args, _ := json.Marshal(map[string]any{
							"path":     second.Name + "/" + file,
							"old_text": "old",
							"new_text": "edited-" + bid,
							"save":     true,
						})
						v, _ := json.Marshal(string(args))
						return p0SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"doedit","type":"function","function":{"name":"editor_edit","arguments":` + string(v) + `}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"complete"},"finish_reason":"stop"}]}`), nil
				})
				return b
			}
			makeEditBackend("from")
			makeEditBackend("to")

			send := func(prompt string) {
				round.Add(1)
				a.ai.input = prompt
				a.submitAIComposer()
				for dl := time.Now().Add(6 * time.Second); time.Now().Before(dl) && m.PendingApproval(id) == nil && m.IsRunning(id); {
					time.Sleep(3 * time.Millisecond)
				}
			}

			send("first out of scope edit")
			pending := m.PendingApproval(id)
			if pending == nil || !pending.AllowsCategoryGrant() {
				t.Fatalf("%s: expected category-grantable pending approval, got %+v (status=%q)", tc, pending, a.statusMsg)
			}

			mutateScopeOrRoute := func() {
				switch tc {
				case "stable":
					return
				case "pin":
					if _, err := m.TogglePinSession(a.eng.RootDir(), id); err != nil {
						t.Fatal(err)
					}
				case "waiting-scope", "waiting-scope-once":
					if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.ScopeRoot = third.Name }); err != nil {
						t.Fatal(err)
					}
				case "waiting-scope-cycle":
					if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.ScopeRoot = third.Name }); err != nil {
						t.Fatal(err)
					}
					if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.ScopeRoot = first.Name }); err != nil {
						t.Fatal(err)
					}
				case "waiting-follow":
					if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.FollowActiveFile = true }); err != nil {
						t.Fatal(err)
					}
				case "waiting-foreign-scope-cycle":
					other := r15TestPeerManager(t, a, id)
					if err := other.UpdateSessionErr(id, func(x *ai.Session) { x.ScopeRoot = third.Name }); err != nil {
						t.Fatal(err)
					}
					if err := other.UpdateSessionErr(id, func(x *ai.Session) { x.ScopeRoot = first.Name }); err != nil {
						t.Fatal(err)
					}
				case "waiting-foreign-route":
					other := r15TestPeerManager(t, a, id)
					if err := other.UpdateSessionErr(id, func(x *ai.Session) { x.BackendID = "to" }); err != nil {
						t.Fatal(err)
					}
				}
			}

			waiting := strings.HasPrefix(tc, "waiting")
			if waiting {
				mutateScopeOrRoute()
			}
			if tc == "waiting-scope-once" {
				if !m.ResolveApprovalRequest(pending, ai.DecisionAllowOnce) {
					t.Fatal("expected one-shot approval resolution to succeed")
				}
			} else {
				tt := ui.NewTester(func(c *ui.Context) {
					if p := m.PendingApproval(id); p != nil {
						a.aiStickyApprovalCard(c, a.activePalette(c), p)
					}
				}, 800, 560)
				tt.Frame()
				if err := tt.Click(a.tr("本会话允许", "Allow Session")); err != nil {
					t.Fatalf("%s: click Allow Session: %v (texts=%v)", tc, err, tt.Texts())
				}
				tt.Frame()
			}
			r21WaitNotRunning(t, m, id)
			r21DrainUI(q)

			if !waiting {
				mutateScopeOrRoute()
			}
			if tc == "waiting-foreign-route" {
				saved, err := m.Store().Load(a.eng.RootDir(), id)
				if err != nil {
					t.Fatal(err)
				}
				m.PutSession(saved)
			}

			send("second out of scope edit")
			secondCard := m.PendingApproval(id) != nil
			if secondCard {
				m.ResolveApproval(id, ai.DecisionDeny)
			}
			r21WaitNotRunning(t, m, id)
			r21DrainUI(q)

			v1 := r15TestReadFile(filepath.Join(peer, "first.txt"))
			v2 := r15TestReadFile(filepath.Join(peer, "second.txt"))
			if secondCalls.Load() != 2 || firstCalls.Load() < 1 {
				t.Fatalf("%s: missing tool rounds (first=%d second=%d)", tc, firstCalls.Load(), secondCalls.Load())
			}
			if tc == "stable" || tc == "pin" {
				if secondCard || v2 == "old\n" {
					t.Fatalf("%s: positive control failed (secondCard=%v v2=%q)", tc, secondCard, v2)
				}
				return
			}
			if waiting && !strings.Contains(tc, "scope-cycle") && v1 != "old\n" {
				t.Fatalf("%s: first write proceeded despite scope/route drift (v1=%q)", tc, v1)
			}
			if !secondCard || v2 != "old\n" {
				t.Fatalf("%s: stale category grant was reused (secondCard=%v v2=%q)", tc, secondCard, v2)
			}
		})
	}
}

func TestR21ACPProtocolHelper(t *testing.T) {
	if os.Getenv("R21_ACP_HELPER") != "yes" {
		return
	}
	dir := os.Getenv("R21_ACP_DIR")
	if dir == "" {
		os.Exit(2)
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 4096), 2<<20)
	for sc.Scan() {
		var v struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(sc.Bytes(), &v) != nil || v.ID == nil {
			continue
		}
		resBody := map[string]any{}
		resp := map[string]any{"id": v.ID, "jsonrpc": "2.0", "result": resBody}
		switch v.Method {
		case "initialize":
			resBody["protocolVersion"] = 1
			resBody["agentCapabilities"] = map[string]bool{"loadSession": true}
		case "session/new", "session/load":
			_ = os.WriteFile(filepath.Join(dir, "ready"), []byte(v.Method), 0600)
			for until := time.Now().Add(14 * time.Second); time.Now().Before(until); {
				if _, err := os.Stat(filepath.Join(dir, "ok")); err == nil {
					break
				}
				time.Sleep(3 * time.Millisecond)
			}
			resBody["sessionId"] = "fixture-A"
			if os.Getenv("R21_ACP_REJECT") == "yes" {
				delete(resp, "result")
				resp["error"] = map[string]any{"code": -32603, "message": "fixture refused setup"}
			}
		case "session/prompt":
			_ = os.WriteFile(filepath.Join(dir, "prompt"), sc.Bytes(), 0600)
			fmt.Println(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fixture-A","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fixture answer"}}}}`)
			resBody["stopReason"] = "end_turn"
		}
		data, _ := json.Marshal(resp)
		fmt.Println(string(data))
	}
	os.Exit(0)
}

// TestR21UINativeAndCLIHandoffDriftAndUnsentRollback verifies R21 P0-1 & P1-2
// end-to-end across ACP, OpenAI, and Claude CLI backends:
//   - Route/model/delete drift during ACP session handshake or CLI --help probe
//     blocks outbound dispatch (zero prompt/attachment delivered to stale backend).
//   - GuaranteedUnsent exits (stop, setup-failure, missing-binary, missing-model,
//     invalid-endpoint) roll back uncommitted history cleanly and never replay
//     unsent prompts onto backend B.
//   - After-dispatch transport errors (HTTP EOF after RoundTrip) are NOT rolled
//     back into composer draft or pending reconfirm.
func TestR21UINativeAndCLIHandoffDriftAndUnsentRollback(t *testing.T) {
	nativeCases := []string{
		"control",
		"pin",
		"switch",
		"external",
		"load-external",
		"delete",
		"stop",
		"setup-failure",
		"missing-binary",
		"missing-model",
		"invalid-endpoint",
		"after-dispatch",
	}
	for _, tc := range nativeCases {
		t.Run("native-"+tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			m, ws := a.ai.mgr, a.eng.RootDir()
			d := t.TempDir()
			path := func(n string) string { return filepath.Join(d, n) }

			proto := &ai.ACPBackend{
				Info: ai.DiscoveredACP{
					ID:      "acp:r21mock",
					Name:    "local-acp",
					Binary:  "fixture",
					Path:    os.Args[0],
					Args:    []string{"-test.run=^TestR21ACPProtocolHelper$"},
					Env:     map[string]string{"R21_ACP_HELPER": "yes", "R21_ACP_DIR": d},
					Enabled: true,
				},
				GodeBinaryPath: os.Args[0],
				Broker:         m.Broker(),
			}
			if tc == "setup-failure" {
				proto.Info.Env["R21_ACP_REJECT"] = "yes"
			}
			defer proto.Close()
			m.RegisterBackend(proto)

			var origin ai.Backend = proto
			var httpCalls atomic.Int32
			if tc == "missing-binary" {
				proto.Info.Path = path("nonexistent-acp-fixture")
			}
			if tc == "missing-model" || tc == "invalid-endpoint" || tc == "after-dispatch" {
				old := r15TestRegisterEditBackend(a, "fake21", "x", "y")
				if tc == "missing-model" {
					old.Preset.Model = ""
				}
				if tc == "invalid-endpoint" {
					old.Preset.BaseURL = "https://[malformed"
				}
				old.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					httpCalls.Add(1)
					return nil, io.ErrUnexpectedEOF
				})
				origin = old
			}

			s := ai.NewDraftSession(ws, origin.ID(), origin.Kind(), "", ai.ModeAgent, ai.ApprovalAuto)
			s.Messages = []ai.Message{{ID: "seed", Role: "user", Text: "original", Done: true}}
			if strings.HasPrefix(tc, "load-") {
				s.CLISessionID = "fixture-A"
			}
			id := s.ID
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			m.GetRuntime(ws, id)
			a.selectAIConversation(id)

			r := newR17RouteRecorder(t)
			next := r.register(a, "to", "b")
			var replay atomic.Bool
			next.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				replay.Store(strings.Contains(string(raw), "unique-question-R21"))
				return p0SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
			})

			const secret = "unique-question-R21"
			a.ai.input = secret
			a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "f.txt", Content: "file-payload-R21"}}
			a.submitAIComposer()

			failedInit := tc == "missing-binary" || tc == "missing-model" || tc == "invalid-endpoint" || tc == "after-dispatch"
			if !failedInit {
				for until := time.Now().Add(8 * time.Second); time.Now().Before(until) && m.IsRunning(id) && r15TestReadFile(path("ready")) == ""; {
					time.Sleep(4 * time.Millisecond)
				}
				if r15TestReadFile(path("ready")) == "" {
					t.Fatalf("%s: ACP helper never reached session setup (status=%q)", tc, a.statusMsg)
				}
				switch tc {
				case "pin":
					if _, err := m.TogglePinSession(ws, id); err != nil {
						t.Fatal(err)
					}
				case "switch":
					r16ClickBackendOptionRow(t, a, id, next, "to", "model-two")
				case "external", "load-external":
					b := r21NewPeerApp(t, a, id)
					peerTo := r.register(b, "to", "b")
					r16ClickBackendOptionRow(t, b, id, peerTo, "to", "model-two")
				case "delete":
					if err := r15TestPeerManager(t, a, id).DeleteSession(ws, id); err != nil {
						t.Fatal(err)
					}
				case "stop":
					a.stopAITurnPreservingQueue(id)
				}
				if err := os.WriteFile(path("ok"), []byte("continue"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			r21WaitNotRunning(t, m, id)
			r21DrainUI(q)

			rawPrompt := r15TestReadFile(path("prompt"))
			onA := strings.Contains(rawPrompt, secret)
			attOnA := strings.Contains(rawPrompt, "file-payload-R21")
			disk, _ := m.Store().Load(ws, id)
			recorded := false
			if disk != nil {
				for _, msg := range disk.Messages {
					if msg.Role == "user" && msg.Text == secret {
						recorded = true
					}
				}
			}
			pending := len(m.PendingReconfirmEntries(id))
			draft := a.ai.input

			if tc == "stop" || tc == "setup-failure" || failedInit {
				r16ClickBackendOptionRow(t, a, id, next, "to", "model-two")
				a.ai.input = "unrelated question"
				a.ai.attachments = nil
				a.submitAIComposer()
				r21WaitNotRunning(t, m, id)
				r21DrainUI(q)
			}

			switch tc {
			case "control", "pin":
				if !onA || !attOnA || !recorded {
					t.Fatalf("%s: positive control failed (onA=%v att=%v recorded=%v)", tc, onA, attOnA, recorded)
				}
			case "after-dispatch":
				if httpCalls.Load() != 1 || draft != "" || pending != 0 {
					t.Fatalf("after-dispatch: unexpected recovery (httpCalls=%d draft=%q pending=%d)", httpCalls.Load(), draft, pending)
				}
			case "stop", "setup-failure", "missing-binary", "missing-model", "invalid-endpoint":
				if httpCalls.Load() != 0 || onA || recorded || replay.Load() {
					t.Fatalf("%s: unsent prompt leaked (httpCalls=%d onA=%v recorded=%v replayB=%v)",
						tc, httpCalls.Load(), onA, recorded, replay.Load())
				}
			default:
				if onA || attOnA {
					t.Fatalf("%s: stale ACP backend received prompt after drift (onA=%v att=%v)", tc, onA, attOnA)
				}
			}
		})
	}

	if runtime.GOOS != "windows" {
		for _, tc := range []string{"control", "route", "external", "model", "delete", "stop"} {
			t.Run("cli-"+tc, func(t *testing.T) {
				d := t.TempDir()
				file := func(n string) string { return filepath.Join(d, n) }
				bin := file("claude")
				script := `#!/bin/sh
if [ "$1" = "--help" ]; then
 echo ready > "$R21_CLI_DIR/ready"
 i=0
 while [ ! -e "$R21_CLI_DIR/ok" ] && [ "$i" -lt 250 ]; do sleep 0.01; i=$((i+1)); done
 echo '--system-prompt-snapshot'
 exit 0
fi
echo "$@" > "$R21_CLI_DIR/args"
while IFS= read -r line; do
 printf '%s\n' "$line" > "$R21_CLI_DIR/input"
 echo '{"type":"system","subtype":"init","session_id":"old-r21","model":"model-two"}'
 echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"local"}}}'
 echo '{"type":"result","subtype":"success","session_id":"old-r21","is_error":false}'
done
`
				if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("R21_CLI_DIR", d)
				t.Setenv("PATH", d+":"+os.Getenv("PATH"))

				a, _ := newPlanATestApp(t)
				q := r15TestUIQueue(t, a)
				m := a.ai.mgr
				root := a.eng.RootDir()
				be := &ai.ClaudeCLIBackend{GodeBinaryPath: bin, PersistentStream: true}
				if be.ResolvedBinaryPath() != bin {
					t.Fatalf("expected stub CLI binary %q, got %q", bin, be.ResolvedBinaryPath())
				}
				m.RegisterBackend(be)
				defer be.Close()

				s := ai.NewDraftSession(root, be.ID(), be.Kind(), "model-two", ai.ModeAgent, ai.ApprovalAuto)
				s.Messages = []ai.Message{{ID: "seed", Role: "user", Text: "existing", Done: true}}
				s.CLISessionID = "old-r21"
				if err := m.Store().Save(s); err != nil {
					t.Fatal(err)
				}
				id := s.ID
				m.GetRuntime(root, id)
				a.selectAIConversation(id)

				r := newR17RouteRecorder(t)
				dest := r.register(a, "to", "b")
				a.ai.input = "CLI-initial-21"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "file.go", Content: "CLI-attachment-21"}}
				a.submitAIComposer()

				for end := time.Now().Add(6 * time.Second); r15TestReadFile(file("ready")) == "" && m.IsRunning(id) && time.Now().Before(end); {
					time.Sleep(3 * time.Millisecond)
				}
				if r15TestReadFile(file("ready")) == "" || r15TestReadFile(file("input")) != "" {
					t.Fatalf("cli-%s: did not pause cleanly at --help gate (status=%q)", tc, a.statusMsg)
				}

				switch tc {
				case "route":
					r16ClickBackendOptionRow(t, a, id, dest, "to", "model-two")
				case "external":
					b := r21NewPeerApp(t, a, id)
					peerTo := r.register(b, "to", "b")
					r16ClickBackendOptionRow(t, b, id, peerTo, "to", "model-two")
				case "model":
					if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.Model = "changed" }); err != nil {
						t.Fatal(err)
					}
				case "delete":
					if err := r15TestPeerManager(t, a, id).DeleteSession(root, id); err != nil {
						t.Fatal(err)
					}
				case "stop":
					a.stopAITurnPreservingQueue(id)
				}
				if err := os.WriteFile(file("ok"), []byte("yes"), 0600); err != nil {
					t.Fatal(err)
				}
				r21WaitNotRunning(t, m, id)
				r21DrainUI(q)

				rawIn := r15TestReadFile(file("input"))
				args := r15TestReadFile(file("args"))
				recorded := false
				if cur, _ := m.Store().Load(root, id); cur != nil {
					for _, msg := range cur.Messages {
						if strings.Contains(msg.Text, "CLI-initial-21") {
							recorded = true
						}
					}
				}

				if tc == "control" {
					if !strings.Contains(rawIn, "CLI-initial-21") || !strings.Contains(args, "--resume old-r21") {
						t.Fatalf("cli-control failed: input=%q args=%q", rawIn, args)
					}
					return
				}
				if strings.Contains(rawIn, "CLI-initial-21") || strings.Contains(rawIn, "CLI-attachment-21") {
					t.Fatalf("cli-%s: stale CLI consumed prompt after drift (input=%q)", tc, rawIn)
				}
				if tc == "stop" && rawIn == "" && recorded {
					t.Fatal("cli-stop: never handed off but recorded in disk history")
				}
			})
		}
	}
}

type r21GateBody struct {
	once                atomic.Bool
	gate, release, stop chan struct{}
}

func (b *r21GateBody) Read(p []byte) (int, error) {
	if b.once.CompareAndSwap(false, true) {
		close(b.gate)
	}
	select {
	case <-b.release:
		return 0, io.EOF
	case <-b.stop:
		return 0, os.ErrClosed
	case <-time.After(9 * time.Second):
		return 0, os.ErrDeadlineExceeded
	}
}

func (b *r21GateBody) Close() error { return nil }

// TestR21UIHTTPRedirectSteerAndDowngradeBlocked verifies R21 P0-2 end-to-end:
//   - Every HTTP redirect hop (initial AND steered follow-up, with or without
//     custom CheckRedirect) re-validates frozen canonical origin (scheme + host +
//     effective port) AND live TurnGuard route/model/session state.
//   - HTTPS -> HTTP downgrade, cross-host, cross-port, and route/model/delete
//     drift during 307 response body drain are all blocked cleanly.
//   - Legitimate same-origin HTTPS 307 redirects succeed.
func TestR21UIHTTPRedirectSteerAndDowngradeBlocked(t *testing.T) {
	cases := []string{
		"same",
		"cross",
		"port",
		"downgrade",
		"same-switch",
		"steer-same",
		"steer-cross",
		"steer-switch",
		"steer-model",
		"steer-delete",
		"steer-downgrade",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			a, _ := newPlanATestApp(t)
			q := r15TestUIQueue(t, a)
			r := newR17RouteRecorder(t)
			m := a.ai.mgr
			old, peer, id := r21SeedTwoBackends(t, a, r)

			steer := strings.HasPrefix(tc, "steer")
			hold := strings.HasSuffix(tc, "switch") || strings.HasSuffix(tc, "delete") || strings.HasSuffix(tc, "model")
			var calls atomic.Int32
			var delivered atomic.Bool
			gate, proceed, abort := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(abort)

			old.HTTPClient.CheckRedirect = nil
			old.HTTPClient.Transport = r6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				buf, _ := io.ReadAll(req.Body)
				if steer && n == 1 {
					close(r.entered)
					select {
					case <-r.release:
					case <-abort:
						return nil, os.ErrClosed
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return p0SSEResponse(`{"choices":[{"delta":{"content":"first"},"finish_reason":"stop"}]}`), nil
				}
				if n == 1 || (steer && n == 2) {
					u := "https://a.example.invalid/redirected"
					switch {
					case strings.HasSuffix(tc, "cross"):
						u = "https://peer.example.invalid/redirected"
					case tc == "port":
						u = "https://a.example.invalid:1443/redirected"
					case strings.HasSuffix(tc, "downgrade"):
						u = "http://a.example.invalid/redirected"
					}
					var body io.ReadCloser = io.NopCloser(strings.NewReader(""))
					if hold {
						body = &r21GateBody{gate: gate, release: proceed, stop: abort}
					}
					return &http.Response{
						StatusCode: 307,
						Status:     "307 Temporary Redirect",
						Body:       body,
						Header:     http.Header{"Location": []string{u}},
						Request:    req,
					}, nil
				}
				delivered.Store(strings.Contains(string(buf), "R21-only-A") && strings.Contains(string(buf), "R21-content"))
				return p0SSEResponse(`{"choices":[{"delta":{"content":"final"},"finish_reason":"stop"}]}`), nil
			})

			setPrompt := func() {
				a.ai.input = "R21-only-A"
				a.ai.attachments = []ai.ContextAttachment{{Kind: "file", Path: "note", Content: "R21-content"}}
			}
			if steer {
				a.ai.input = "start"
			} else {
				setPrompt()
			}
			a.submitAIComposer()
			if steer {
				select {
				case <-r.entered:
				case <-time.After(6 * time.Second):
					t.Fatal("first steer turn did not enter transport")
				}
				setPrompt()
				a.submitAIComposer()
				close(r.release)
			}
			if hold {
				select {
				case <-gate:
				case <-time.After(8 * time.Second):
					t.Fatal("timed out waiting for 307 redirect body drain gate")
				}
				switch tc {
				case "steer-delete":
					if err := r15TestPeerManager(t, a, id).DeleteSession(a.eng.RootDir(), id); err != nil {
						t.Fatal(err)
					}
				case "steer-model":
					if err := m.UpdateSessionErr(id, func(x *ai.Session) { x.Model = "next" }); err != nil {
						t.Fatal(err)
					}
				default:
					r16ClickBackendOptionRow(t, a, id, peer, "to", "model-two")
				}
				close(proceed)
			}
			r21WaitNotRunning(t, m, id)
			r21DrainUI(q)

			if tc == "same" || tc == "steer-same" {
				if !delivered.Load() {
					t.Fatalf("%s: same-origin redirect control failed (calls=%d)", tc, calls.Load())
				}
				return
			}
			if delivered.Load() {
				t.Fatalf("%s: payload replayed across drifted route or insecure redirect (calls=%d)", tc, calls.Load())
			}
		})
	}
}

// TestR21UIReviewVerificationPreservesDetachedHEADOID verifies R21 D1 UI wiring:
//   - captureLiveExecutionDirIdentity preserves exact detached HEAD OID and fails
//     verification immediately if HEAD moves to another detached commit.
//   - agentReviewTab verification (runAgentVerifyAsync) propagates shared
//     GitExecutionIdentity with frozen detached HEAD OID so switching detached
//     commits mid-verification rejects the stale result and never marks passed.
func TestR21UIReviewVerificationPreservesDetachedHEADOID(t *testing.T) {
	ws := t.TempDir()
	r15TestInitRepo(t, ws)
	mustRunGitInDir(t, ws, "config", "user.email", "test@example.com")
	mustRunGitInDir(t, ws, "config", "user.name", "Test")

	ready := filepath.Join(t.TempDir(), "ready")
	release := filepath.Join(t.TempDir(), "release")
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module r21detached\n\ngo 1.24\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testSrc := fmt.Sprintf(`package r21detached
import ("os"; "testing"; "time")
func TestDetachedGate(t *testing.T) {
	if os.Getenv("R21_GATE") == "1" {
		_ = os.WriteFile(%q, []byte("1"), 0600)
		for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); {
			if _, err := os.Stat(%q); err == nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("gate timeout")
	}
}
`, ready, release)
	if err := os.WriteFile(filepath.Join(ws, "gate_test.go"), []byte(testSrc), 0600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, ws, "add", ".")
	mustRunGitInDir(t, ws, "commit", "-qm", "commit A")
	shaA := strings.TrimSpace(mustRunGitInDir(t, ws, "rev-parse", "HEAD"))

	if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("second commit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mustRunGitInDir(t, ws, "add", "note.txt")
	mustRunGitInDir(t, ws, "commit", "-qm", "commit B")
	shaB := strings.TrimSpace(mustRunGitInDir(t, ws, "rev-parse", "HEAD"))

	// Detach at commit A.
	mustRunGitInDir(t, ws, "checkout", "-q", "--detach", shaA)

	eng, err := engine.New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)

	a := &App{eng: eng, cfg: config.Default()}
	a.ai.mgr = ai.NewManager(eng, ai.NewSessionStore(t.TempDir()), nil)
	a.ai.mgrAtomic.Store(a.ai.mgr)
	defer a.ai.mgr.Close()

	// 1. captureLiveExecutionDirIdentity freezes detached OID A and fails after checkout to detached OID B.
	physID := a.captureLiveExecutionDirIdentity(ws, ws)
	if err := physID.verify(); err != nil {
		t.Fatalf("expected initial detached HEAD verify to pass, got %v", err)
	}
	mustRunGitInDir(t, ws, "checkout", "-q", "--detach", shaB)
	if err := physID.verify(); err == nil {
		t.Fatal("expected captureLiveExecutionDirIdentity.verify() to fail after detached HEAD moved from commit A to commit B")
	}

	// Restore detached commit A for review verification check.
	mustRunGitInDir(t, ws, "checkout", "-q", "--detach", shaA)

	// 2. agentReviewTab.runAgentVerifyAsync:
	//   - stable-detached (positive control): staying on detached commit A passes.
	//   - switch-detached: moving detached HEAD commit A -> commit B mid-verify fails closed.
	for _, tc := range []string{"stable-detached", "switch-detached"} {
		t.Run(tc, func(t *testing.T) {
			mustRunGitInDir(t, ws, "checkout", "-q", "--detach", shaA)
			_ = os.Remove(ready)
			_ = os.Remove(release)
			eng.InvalidateLastTestReport()

			hub := ai.NewHub(t.TempDir())
			a.ai.delegationHub = hub
			q := r15TestUIQueue(t, a)

			winID := a.windowID()
			hub.RegisterWindow(winID, canonicalAgentDir(ws))

			spec := &ai.TargetSpec{
				TargetID:            "t-r21-" + tc,
				RunID:               "run-r21-" + tc,
				Version:             1,
				Title:               "Detached Review",
				RepoCanonicalID:     canonicalAgentDir(ws),
				Workdir:             canonicalAgentDir(ws),
				Location:            ai.LocationLive,
				Permission:          ai.PermAutomatic,
				Availability:        ai.AvailAvailable,
				CleanupState:        ai.CleanupNone,
				LandState:           ai.LandNone,
				ExecState:           ai.ExecCompleted,
				VerifyCmd:           "go test -run TestDetachedGate .",
				VerifyState:         ai.VerifyUnverified,
				OriginBaseCommitSHA: shaA,
				BaseCommitSHA:       shaA,
				HeadCommitSHA:       shaA,
				CreatedAt:           time.Now(),
				UpdatedAt:           time.Now(),
			}
			if err := hub.UpsertTargetCASRun(spec, "", 0); err != nil {
				t.Fatal(err)
			}
			rt := &agentReviewTab{
				key:      "target:" + spec.TargetID,
				targetID: spec.TargetID,
				runID:    spec.RunID,
				repoRoot: canonicalAgentDir(ws),
				workdir:  canonicalAgentDir(ws),
				access:   ai.AccessManage,
			}

			t.Setenv("R21_GATE", "1")
			a.runAgentDiskVerifyAsync(rt, spec)

			for dl := time.Now().Add(15 * time.Second); time.Now().Before(dl); {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := os.Stat(ready); err != nil {
				t.Fatalf("%s: review verify test never reached gate (actionErr=%q)", tc, rt.actionErr)
			}

			if tc == "switch-detached" {
				// Move detached HEAD from commit A -> commit B while verification is in-flight.
				mustRunGitInDir(t, ws, "checkout", "-q", "--detach", shaB)
				time.Sleep(150 * time.Millisecond)
			}
			_ = os.WriteFile(release, []byte("go"), 0600)

			r15TestPumpUI(t, q, func() bool {
				cur := hub.Target(spec.TargetID)
				return !rt.verifying && cur != nil && cur.VerifyState != ai.VerifyVerifying
			})

			cur := hub.Target(spec.TargetID)
			if tc == "stable-detached" {
				if cur == nil || cur.VerifyState != ai.VerifyPassed {
					t.Fatalf("stable-detached: expected VerifyPassed, got %+v (actionErr=%q)", cur, rt.actionErr)
				}
				return
			}
			if cur == nil || cur.VerifyState == ai.VerifyPassed {
				t.Fatalf("switch-detached: detached HEAD commit switch during review verification must NEVER mark VerifyPassed, got %+v", cur)
			}
			if rep := eng.LastTestReport(); rep != nil && rep.PassedVerificationGate() {
				t.Fatalf("switch-detached: detached HEAD commit switch must NEVER cache a passing LastTestReport, got %+v", rep)
			}
		})
	}
}
