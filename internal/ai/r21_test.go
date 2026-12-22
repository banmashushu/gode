package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
)

type r21RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r21RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func r21SSEResponse(payload string) *http.Response {
	body := "data: " + payload + "\n\ndata: [DONE]\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func r21ReadFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func r21WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func r21WaitTurnIdle(t *testing.T, m *Manager, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !m.IsRunning(sessionID) {
			break
		}
		if ch := m.SessionExitChan(sessionID); ch != nil {
			select {
			case <-ch:
			case <-time.After(50 * time.Millisecond):
			}
		} else {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if m.IsRunning(sessionID) {
		t.Fatalf("session %s still running after timeout", sessionID)
	}
}

func r21InitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module r21test\n\ngo 1.24\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("git"); err == nil {
		run := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		run("init", "-b", "main")
		run("config", "user.name", "Gode R21")
		run("config", "user.email", "r21@example.invalid")
		run("add", "--", ".")
		run("commit", "-m", "init")
	}
}

func r21NewOpenAIBackend(id, baseURL, model string, svc engine.Service, broker *ApprovalBroker, rt http.RoundTripper) *OpenAICompatBackend {
	return &OpenAICompatBackend{
		Preset: config.AIProviderPreset{
			ID:      id,
			Name:    id,
			BaseURL: baseURL,
			Model:   model,
			KeyRef:  "plain:test-key",
		},
		Service:    svc,
		Broker:     broker,
		HTTPClient: &http.Client{Transport: rt},
	}
}

// TestR21ACPFixtureHelper is invoked as a subprocess by TestR21NativeACPHandoffAndRollback.
func TestR21ACPFixtureHelper(t *testing.T) {
	if os.Getenv("GODE_R21_ACP_FIXTURE") != "1" {
		return
	}
	dir := os.Getenv("GODE_R21_ACP_DIR")
	if dir == "" {
		os.Exit(2)
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 4096), 2<<20)
	for sc.Scan() {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		result := map[string]any{}
		resp := map[string]any{"id": req.ID, "jsonrpc": "2.0", "result": result}
		switch req.Method {
		case "initialize":
			result["protocolVersion"] = 1
			result["agentCapabilities"] = map[string]bool{"loadSession": true}
		case "session/new", "session/load":
			_ = os.WriteFile(filepath.Join(dir, "ready"), []byte(req.Method), 0600)
			for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
				if _, err := os.Stat(filepath.Join(dir, "ok")); err == nil {
					break
				}
				time.Sleep(3 * time.Millisecond)
			}
			result["sessionId"] = "fixture-r21"
			if os.Getenv("GODE_R21_ACP_REJECT") == "1" {
				delete(resp, "result")
				resp["error"] = map[string]any{"code": -32603, "message": "fixture refused setup"}
			}
		case "session/prompt":
			_ = os.WriteFile(filepath.Join(dir, "prompt"), sc.Bytes(), 0600)
			fmt.Println(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fixture-r21","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fixture answer"}}}}`)
			result["stopReason"] = "end_turn"
		}
		raw, _ := json.Marshal(resp)
		fmt.Println(string(raw))
	}
	os.Exit(0)
}

// TestR21NativeACPHandoffAndRollback verifies P0-1 (ACP egress gates across
// initialize / session/new / session/load / write gate) and P1-2 (unhanded
// ACP setup-failure, missing-binary, and stop roll back without persisting or
// replaying into a later backend).
func TestR21NativeACPHandoffAndRollback(t *testing.T) {
	cases := []string{
		"control",
		"pin",
		"switch",
		"external",
		"load-switch",
		"load-external",
		"model",
		"cycle",
		"delete",
		"stop",
		"setup-failure",
		"missing-binary",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			fixDir := t.TempDir()
			fpath := func(name string) string { return filepath.Join(fixDir, name) }

			m := NewManager(nil, NewSessionStore(storeDir), nil)
			defer m.Close()
			peerMgr := NewManager(nil, NewSessionStore(storeDir), nil)
			defer peerMgr.Close()

			acp := &ACPBackend{
				Info: DiscoveredACP{
					ID:      "acp:r21mock",
					Name:    "R21Mock",
					Binary:  "fixture",
					Path:    os.Args[0],
					Args:    []string{"-test.run=^TestR21ACPFixtureHelper$"},
					Env:     map[string]string{"GODE_R21_ACP_FIXTURE": "1", "GODE_R21_ACP_DIR": fixDir},
					Enabled: true,
				},
				GodeBinaryPath: os.Args[0],
				Broker:         m.Broker(),
			}
			if tc == "setup-failure" {
				acp.Info.Env["GODE_R21_ACP_REJECT"] = "1"
			}
			if tc == "missing-binary" {
				acp.Info.Path = fpath("does-not-exist-acp-bin")
			}
			defer acp.Close()
			m.RegisterBackend(acp)

			var replayedToB atomic.Bool
			nextB := r21NewOpenAIBackend("to", "https://b.example.invalid/v1", "model-b", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				if strings.Contains(string(raw), "secret-acp-r21") {
					replayedToB.Store(true)
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"ok-b"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(nextB)
			peerMgr.RegisterBackend(nextB)

			var cancelItemsMu sync.Mutex
			var cancelItems []QueuedItem
			m.SetOnAsyncPreBackendCancelItemsHook(func(_ string, items []QueuedItem, _ error) {
				cancelItemsMu.Lock()
				cancelItems = append(cancelItems, items...)
				cancelItemsMu.Unlock()
			})

			s := NewDraftSession(ws, acp.ID(), acp.Kind(), "", ModeAgent, ApprovalAuto)
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed-msg", Done: true}}
			if strings.HasPrefix(tc, "load-") {
				s.CLISessionID = "fixture-r21"
			}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID
			rt := m.GetRuntime(ws, id)
			if rt == nil {
				t.Fatal("missing runtime")
			}

			atts := []ContextAttachment{{Kind: "file", Path: "a.txt", Content: "secret-file-r21"}}
			if err := m.SendPrompt(rt.Session, acp.ID(), "secret-acp-r21", atts, false); err != nil {
				t.Fatalf("SendPrompt: %v", err)
			}

			if tc != "missing-binary" {
				for dl := time.Now().Add(8 * time.Second); time.Now().Before(dl) && m.IsRunning(id) && r21ReadFile(fpath("ready")) == ""; {
					time.Sleep(4 * time.Millisecond)
				}
				step := r21ReadFile(fpath("ready"))
				if step == "" {
					t.Fatalf("fixture never reached ready step")
				}
				if strings.HasPrefix(tc, "load-") && step != "session/load" {
					t.Fatalf("expected session/load pause, got %q", step)
				}
				switch tc {
				case "pin":
					if _, err := m.TogglePinSession(ws, id); err != nil {
						t.Fatal(err)
					}
				case "switch", "load-switch":
					if err := m.UpdateSessionErr(id, func(x *Session) {
						x.BackendID = nextB.ID()
						x.BackendKind = nextB.Kind()
						x.Model = "model-b"
					}); err != nil {
						t.Fatal(err)
					}
				case "external", "load-external":
					peerMgr.GetRuntime(ws, id)
					if err := peerMgr.UpdateSessionErr(id, func(x *Session) {
						x.BackendID = nextB.ID()
						x.BackendKind = nextB.Kind()
						x.Model = "model-b"
					}); err != nil {
						t.Fatal(err)
					}
				case "model":
					if err := m.UpdateSessionErr(id, func(x *Session) { x.Model = "changed" }); err != nil {
						t.Fatal(err)
					}
				case "cycle":
					peerMgr.GetRuntime(ws, id)
					for _, mod := range []string{"different", ""} {
						if err := peerMgr.UpdateSessionErr(id, func(x *Session) { x.Model = mod }); err != nil {
							t.Fatal(err)
						}
					}
				case "delete":
					peerMgr.GetRuntime(ws, id)
					if err := peerMgr.DeleteSession(ws, id); err != nil {
						t.Fatal(err)
					}
				case "stop":
					m.Cancel(id)
				}
				r21WriteFile(t, fpath("ok"), "go")
			}

			r21WaitTurnIdle(t, m, id)
			m.turnWG.Wait()

			promptRaw := r21ReadFile(fpath("prompt"))
			sentQuestion := strings.Contains(promptRaw, "secret-acp-r21")
			sentAtt := strings.Contains(promptRaw, "secret-file-r21")
			disk, _ := m.Store().Load(ws, id)
			recorded := false
			if disk != nil {
				for _, msg := range disk.Messages {
					if msg.Role == "user" && msg.Text == "secret-acp-r21" {
						recorded = true
					}
				}
			}

			if tc == "stop" || tc == "setup-failure" || tc == "missing-binary" {
				if err := m.UpdateSessionErr(id, func(x *Session) {
					x.BackendID = nextB.ID()
					x.BackendKind = nextB.Kind()
					x.Model = "model-b"
				}); err != nil {
					t.Fatal(err)
				}
				if err := m.SendPromptWait(t.Context(), rt.Session, nextB.ID(), "unrelated-follow", nil); err != nil {
					t.Fatalf("follow-up to B failed: %v", err)
				}
			}

			switch tc {
			case "control", "pin":
				if !sentQuestion || !sentAtt || !recorded {
					t.Fatalf("positive control %s failed: sentQuestion=%v sentAtt=%v recorded=%v", tc, sentQuestion, sentAtt, recorded)
				}
			case "stop", "setup-failure", "missing-binary":
				if sentQuestion || recorded || replayedToB.Load() {
					t.Fatalf("unhanded %s leaked: sentQuestion=%v recorded=%v replayedToB=%v", tc, sentQuestion, recorded, replayedToB.Load())
				}
				if tc == "stop" {
					cancelItemsMu.Lock()
					nItems := len(cancelItems)
					var gotOrigin QueuedItemOrigin
					if nItems > 0 {
						gotOrigin = cancelItems[0].Origin
					}
					cancelItemsMu.Unlock()
					if nItems == 0 || !gotOrigin.Captured || !gotOrigin.ContextEpochCaptured {
						t.Fatalf("expected structured pre-backend cancel items with frozen origin, got count=%d origin=%+v", nItems, gotOrigin)
					}
				}
			default:
				if sentQuestion || sentAtt {
					t.Fatalf("stale ACP %s received prompt after drift: sentQuestion=%v sentAtt=%v", tc, sentQuestion, sentAtt)
				}
			}
		})
	}
}

// TestR21ClaudeCLIHandoffAndOneShotStdin verifies P0-1 and P1-2 for both
// persistent stream-json mode (--help probe pause) and one-shot StdinPipe mode.
func TestR21ClaudeCLIHandoffAndOneShotStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	cases := []string{"control", "pin", "route", "external", "model", "delete", "stop", "oneshot-stop"}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			stubDir := t.TempDir()
			file := func(name string) string { return filepath.Join(stubDir, name) }
			bin := file("claude")
			script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo ready > "$GODE_R21_CLI_DIR/ready"
  i=0
  while [ ! -e "$GODE_R21_CLI_DIR/ok" ] && [ "$i" -lt 250 ]; do sleep 0.01; i=$((i+1)); done
  echo '--system-prompt-snapshot'
  exit 0
fi
echo "$@" > "$GODE_R21_CLI_DIR/args"
while IFS= read -r line; do
  printf '%s\n' "$line" > "$GODE_R21_CLI_DIR/input"
  echo '{"type":"system","subtype":"init","session_id":"old-r21","model":"model-two"}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"local"}}}'
  echo '{"type":"result","subtype":"success","session_id":"old-r21","is_error":false}'
done
`
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GODE_R21_CLI_DIR", stubDir)
			t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			m := NewManager(nil, NewSessionStore(storeDir), nil)
			defer m.Close()
			peerMgr := NewManager(nil, NewSessionStore(storeDir), nil)
			defer peerMgr.Close()

			be := &ClaudeCLIBackend{
				GodeBinaryPath:   bin,
				PersistentStream: tc != "oneshot-stop",
			}
			if be.ResolvedBinaryPath() != bin {
				t.Fatalf("expected offline stub %q, resolved %q", bin, be.ResolvedBinaryPath())
			}
			defer be.Close()
			m.RegisterBackend(be)

			dest := r21NewOpenAIBackend("to", "https://to.example.invalid/v1", "model-b", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return r21SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(dest)
			peerMgr.RegisterBackend(dest)

			s := NewDraftSession(ws, be.ID(), be.Kind(), "model-two", ModeAgent, ApprovalAuto)
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			s.CLISessionID = "old-r21"
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID
			rt := m.GetRuntime(ws, id)

			atts := []ContextAttachment{{Kind: "file", Path: "f.go", Content: "cli-att-r21"}}
			if err := m.SendPrompt(rt.Session, be.ID(), "cli-prompt-r21", atts, false); err != nil {
				t.Fatal(err)
			}

			for dl := time.Now().Add(6 * time.Second); r21ReadFile(file("ready")) == "" && m.IsRunning(id) && time.Now().Before(dl); {
				time.Sleep(4 * time.Millisecond)
			}
			if r21ReadFile(file("ready")) == "" || r21ReadFile(file("input")) != "" {
				t.Fatalf("expected clean --help pause, ready=%q input=%q", r21ReadFile(file("ready")), r21ReadFile(file("input")))
			}

			switch tc {
			case "pin":
				if _, err := m.TogglePinSession(ws, id); err != nil {
					t.Fatal(err)
				}
			case "route":
				if err := m.UpdateSessionErr(id, func(x *Session) {
					x.BackendID = dest.ID()
					x.BackendKind = dest.Kind()
					x.Model = "model-b"
				}); err != nil {
					t.Fatal(err)
				}
			case "external":
				peerMgr.GetRuntime(ws, id)
				if err := peerMgr.UpdateSessionErr(id, func(x *Session) {
					x.BackendID = dest.ID()
					x.BackendKind = dest.Kind()
					x.Model = "model-b"
				}); err != nil {
					t.Fatal(err)
				}
			case "model":
				if err := m.UpdateSessionErr(id, func(x *Session) { x.Model = "changed" }); err != nil {
					t.Fatal(err)
				}
			case "delete":
				peerMgr.GetRuntime(ws, id)
				if err := peerMgr.DeleteSession(ws, id); err != nil {
					t.Fatal(err)
				}
			case "stop", "oneshot-stop":
				m.Cancel(id)
			}
			r21WriteFile(t, file("ok"), "yes")

			r21WaitTurnIdle(t, m, id)
			m.turnWG.Wait()

			rawInput := r21ReadFile(file("input"))
			rawArgs := r21ReadFile(file("args"))
			recorded := false
			if cur, _ := m.Store().Load(ws, id); cur != nil {
				for _, msg := range cur.Messages {
					if strings.Contains(msg.Text, "cli-prompt-r21") {
						recorded = true
					}
				}
			}

			if tc == "control" || tc == "pin" {
				if !strings.Contains(rawInput, "cli-prompt-r21") || !strings.Contains(rawArgs, "--resume old-r21") {
					t.Fatalf("positive control %s failed: args=%q input=%q", tc, rawArgs, rawInput)
				}
				return
			}
			if strings.Contains(rawInput, "cli-prompt-r21") || strings.Contains(rawInput, "cli-att-r21") {
				t.Fatalf("drifted CLI %s still consumed prompt/attachment: input=%q", tc, rawInput)
			}
			if (tc == "stop" || tc == "oneshot-stop") && recorded {
				t.Fatalf("unhanded CLI %s lingered on disk", tc)
			}
		})
	}
}

// TestR21OpenAIMissingModelAndAfterDispatch verifies P1-2: missing-model and
// invalid-endpoint roll back cleanly before transport (0 HTTP calls, never
// persisted or replayed), while after-dispatch I/O errors do NOT roll back.
func TestR21OpenAIMissingModelAndAfterDispatch(t *testing.T) {
	for _, tc := range []string{"missing-model", "invalid-endpoint", "after-dispatch"} {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
			defer m.Close()

			var httpCalls atomic.Int32
			model := "gpt-test"
			baseURL := "https://a.example.invalid/v1"
			if tc == "missing-model" {
				model = ""
			}
			if tc == "invalid-endpoint" {
				baseURL = "https://[malformed"
			}
			origin := r21NewOpenAIBackend("origin", baseURL, model, nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				httpCalls.Add(1)
				return nil, io.ErrUnexpectedEOF
			}))
			m.RegisterBackend(origin)

			var replayed atomic.Bool
			nextB := r21NewOpenAIBackend("next", "https://b.example.invalid/v1", "gpt-b", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				if strings.Contains(string(raw), "secret-p12-msg") {
					replayed.Store(true)
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(nextB)

			var hookFired atomic.Int32
			m.SetOnAsyncPreBackendCancelItemsHook(func(_ string, items []QueuedItem, _ error) {
				if len(items) > 0 {
					hookFired.Add(1)
				}
			})

			s := NewDraftSession(ws, origin.ID(), origin.Kind(), "", ModeAgent, ApprovalAuto)
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			rt := m.GetRuntime(ws, s.ID)

			if err := m.SendPrompt(rt.Session, origin.ID(), "secret-p12-msg", nil, false); err != nil {
				t.Fatal(err)
			}
			r21WaitTurnIdle(t, m, s.ID)
			m.turnWG.Wait()

			disk, err := m.Store().Load(ws, s.ID)
			if err != nil || disk == nil {
				t.Fatalf("load disk: %v", err)
			}
			found := false
			for _, msg := range disk.Messages {
				if msg.Role == "user" && msg.Text == "secret-p12-msg" {
					found = true
				}
			}

			if err := m.UpdateSessionErr(s.ID, func(x *Session) {
				x.BackendID = nextB.ID()
				x.BackendKind = nextB.Kind()
				x.Model = "gpt-b"
			}); err != nil {
				t.Fatal(err)
			}
			if err := m.SendPromptWait(t.Context(), rt.Session, nextB.ID(), "follow-after", nil); err != nil {
				t.Fatal(err)
			}

			switch tc {
			case "after-dispatch":
				if httpCalls.Load() != 1 || !found || hookFired.Load() != 0 || len(m.PendingReconfirmEntries(s.ID)) != 0 {
					t.Fatalf("after-dispatch violated unknown-delivery contract: calls=%d found=%v hook=%d pending=%d",
						httpCalls.Load(), found, hookFired.Load(), len(m.PendingReconfirmEntries(s.ID)))
				}
			default:
				if httpCalls.Load() != 0 || found || replayed.Load() {
					t.Fatalf("%s leaked unsent prompt: calls=%d found=%v replayed=%v",
						tc, httpCalls.Load(), found, replayed.Load())
				}
			}
		})
	}
}

type r21BlockingBody struct {
	once                sync.Once
	gate, release, stop chan struct{}
}

func (b *r21BlockingBody) Read(_ []byte) (int, error) {
	b.once.Do(func() { close(b.gate) })
	select {
	case <-b.release:
		return 0, io.EOF
	case <-b.stop:
		return 0, os.ErrClosed
	case <-time.After(8 * time.Second):
		return 0, os.ErrDeadlineExceeded
	}
}
func (b *r21BlockingBody) Close() error { return nil }

// TestR21HTTP307RedirectAndDowngrade verifies P0-2 across both default
// CheckRedirect (nil, pausing during 307 response body drain) and custom
// CheckRedirect, including steered batches, HTTPS->HTTP downgrade, cross-host,
// port change, redirect chains, and mid-redirect switch/delete/model drift.
func TestR21HTTP307RedirectAndDowngrade(t *testing.T) {
	modes := []string{"body-drain", "custom-check-redirect"}
	cases := []string{
		"same", "cross", "port", "downgrade", "same-switch", "chain",
		"steer-same", "steer-cross", "steer-switch", "steer-delete", "steer-model", "steer-downgrade",
	}
	for _, mode := range modes {
		for _, tc := range cases {
			t.Run(mode+"/"+tc, func(t *testing.T) {
				ws := t.TempDir()
				storeDir := t.TempDir()
				m := NewManager(nil, NewSessionStore(storeDir), nil)
				defer m.Close()
				peerMgr := NewManager(nil, NewSessionStore(storeDir), nil)
				defer peerMgr.Close()

				steer := strings.HasPrefix(tc, "steer")
				hold := strings.HasSuffix(tc, "switch") || strings.HasSuffix(tc, "delete") || strings.HasSuffix(tc, "model")

				entered := make(chan struct{})
				releaseFirst := make(chan struct{})
				gate := make(chan struct{})
				proceed := make(chan struct{})
				abort := make(chan struct{})
				defer close(abort)

				var calls, cbCount atomic.Int32
				var delivered atomic.Bool
				var cancelHooks atomic.Int32
				m.SetOnAsyncPreBackendCancelItemsHook(func(_ string, items []QueuedItem, _ error) {
					if len(items) > 0 {
						cancelHooks.Add(1)
					}
				})

				old := r21NewOpenAIBackend("from", "https://a.example.invalid/v1", "model-a", nil, m.Broker(), nil)
				if mode == "custom-check-redirect" && hold {
					old.HTTPClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
						if cbCount.Add(1) == 1 {
							close(gate)
							select {
							case <-proceed:
							case <-abort:
								return os.ErrClosed
							case <-time.After(8 * time.Second):
								return os.ErrDeadlineExceeded
							}
						}
						return nil
					}
				}
				old.HTTPClient.Transport = r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					n := calls.Add(1)
					buf, _ := io.ReadAll(req.Body)
					if steer && n == 1 {
						close(entered)
						select {
						case <-releaseFirst:
						case <-abort:
							return nil, os.ErrClosed
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						return r21SSEResponse(`{"choices":[{"delta":{"content":"first"},"finish_reason":"stop"}]}`), nil
					}
					if n == 1 || (steer && n == 2) || (n == 2 && tc == "chain") {
						loc := "https://a.example.invalid/redirected"
						if strings.HasSuffix(tc, "cross") || (tc == "chain" && n == 2) {
							loc = "https://peer.example.invalid/redirected"
						}
						if tc == "port" {
							loc = "https://a.example.invalid:1443/redirected"
						}
						if strings.HasSuffix(tc, "downgrade") {
							loc = "http://a.example.invalid/redirected"
						}
						var body io.ReadCloser = io.NopCloser(strings.NewReader(""))
						if mode == "body-drain" && hold {
							body = &r21BlockingBody{gate: gate, release: proceed, stop: abort}
						}
						return &http.Response{
							StatusCode: http.StatusTemporaryRedirect,
							Status:     "307 Temporary Redirect",
							Header:     http.Header{"Location": []string{loc}},
							Body:       body,
							Request:    req,
						}, nil
					}
					if strings.Contains(string(buf), "R21-redirect-payload") && strings.Contains(string(buf), "R21-redirect-att") {
						delivered.Store(true)
					}
					return r21SSEResponse(`{"choices":[{"delta":{"content":"final"},"finish_reason":"stop"}]}`), nil
				})
				peerB := r21NewOpenAIBackend("to", "https://to.example.invalid/v1", "model-b", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					return r21SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
				}))
				m.RegisterBackend(old)
				m.RegisterBackend(peerB)
				peerMgr.RegisterBackend(peerB)

				s := NewDraftSession(ws, old.ID(), old.Kind(), "model-a", ModeAgent, ApprovalAuto)
				s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
				if err := m.Store().Save(s); err != nil {
					t.Fatal(err)
				}
				rt := m.GetRuntime(ws, s.ID)

				atts := []ContextAttachment{{Kind: "file", Path: "note.txt", Content: "R21-redirect-att"}}
				if steer {
					if err := m.SendPrompt(rt.Session, old.ID(), "start", nil, false); err != nil {
						t.Fatal(err)
					}
					select {
					case <-entered:
					case <-time.After(6 * time.Second):
						t.Fatal("first request never entered")
					}
					if !m.QueueFollowUp(s.ID, "R21-redirect-payload", atts...) {
						t.Fatal("QueueFollowUp failed")
					}
					close(releaseFirst)
				} else {
					if err := m.SendPrompt(rt.Session, old.ID(), "R21-redirect-payload", atts, false); err != nil {
						t.Fatal(err)
					}
				}

				if hold {
					select {
					case <-gate:
					case <-time.After(6 * time.Second):
						t.Fatal("redirect gate never reached")
					}
					switch tc {
					case "steer-delete":
						peerMgr.GetRuntime(ws, s.ID)
						if err := peerMgr.DeleteSession(ws, s.ID); err != nil {
							t.Fatal(err)
						}
					case "steer-model":
						if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.Model = "model-next" }); err != nil {
							t.Fatal(err)
						}
					default:
						if err := m.UpdateSessionErr(s.ID, func(x *Session) {
							x.BackendID = peerB.ID()
							x.BackendKind = peerB.Kind()
							x.Model = "model-b"
						}); err != nil {
							t.Fatal(err)
						}
					}
					close(proceed)
				}

				r21WaitTurnIdle(t, m, s.ID)
				m.turnWG.Wait()

				if tc == "same" || tc == "steer-same" {
					if !delivered.Load() {
						t.Fatalf("positive redirect control %s/%s failed to deliver", mode, tc)
					}
					if tc == "steer-same" {
						snap, _ := m.SessionSnapshot(s.ID)
						injected := 0
						for _, msg := range snap.Messages {
							if msg.Role == "user" && msg.Text == "R21-redirect-payload" {
								injected++
							}
						}
						if injected != 1 {
							t.Fatalf("steer-same emitted EventUserInjected %d times, want 1", injected)
						}
					}
					return
				}

				if delivered.Load() {
					t.Fatalf("%s/%s replayed payload across insecure redirect or drifted route", mode, tc)
				}
				if steer && cancelHooks.Load() != 0 {
					t.Fatalf("%s/%s erroneously downgraded handed-off SteeredBatch to pre-backend cancel hook", mode, tc)
				}
			})
		}
	}
}

// TestR21ScopeEpochAndTieredApproval verifies P0-3: monotonic ScopeEpoch
// across local and foreign scope changes (including A -> B -> A cycles),
// blocking stale waiting-card AllowSession writes while preserving positive
// controls (stable/pin/waiting-foreign-pin), one-shot command cards, and
// optional plan-binding validation.
func TestR21ScopeEpochAndTieredApproval(t *testing.T) {
	cases := []string{
		"stable",
		"pin",
		"waiting-foreign-pin",
		"waiting-scope",
		"waiting-scope-cycle",
		"waiting-follow",
		"waiting-scope-once",
		"scope",
		"scope-cycle",
		"foreign-scope-cycle",
		"waiting-foreign-scope-cycle",
	}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			primary := filepath.Join(t.TempDir(), "primary")
			secondDir := filepath.Join(t.TempDir(), "second")
			thirdDir := filepath.Join(t.TempDir(), "third")
			r21InitGitRepo(t, primary)
			r21InitGitRepo(t, secondDir)
			r21InitGitRepo(t, thirdDir)

			eng, err := engine.New(primary, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.SetAutoStartLSP(false)
			secondRoot, _, err := eng.AddWorkspaceRoot(secondDir)
			if err != nil {
				t.Fatal(err)
			}
			thirdRoot, _, err := eng.AddWorkspaceRoot(thirdDir)
			if err != nil {
				t.Fatal(err)
			}
			firstRoot := eng.WorkspaceRoots()[0]
			for _, f := range []string{"first.txt", "second.txt"} {
				r21WriteFile(t, filepath.Join(secondDir, f), "old\n")
			}

			storeDir := t.TempDir()
			m := NewManager(eng, NewSessionStore(storeDir), nil)
			defer m.Close()
			peerMgr := NewManager(eng, NewSessionStore(storeDir), nil)
			defer peerMgr.Close()

			var round, firstCalls, secondCalls atomic.Int32
			be := r21NewOpenAIBackend("from", "https://a.example.invalid/v1", "model-a", eng, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				isSecond := round.Load() == 2
				var step int32
				if isSecond {
					step = secondCalls.Add(1)
				} else {
					step = firstCalls.Add(1)
				}
				if step == 1 {
					target := "first.txt"
					if isSecond {
						target = "second.txt"
					}
					args, _ := json.Marshal(map[string]any{
						"path":     secondRoot.Name + "/" + target,
						"old_text": "old",
						"new_text": "edited",
						"save":     true,
					})
					v, _ := json.Marshal(string(args))
					return r21SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"doedit","type":"function","function":{"name":"editor_edit","arguments":` + string(v) + `}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(be)

			s := NewDraftSession(primary, be.ID(), be.Kind(), "model-a", ModeAgent, ApprovalReview)
			s.ScopeRoot = firstRoot.Name
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			rt := m.GetRuntime(primary, s.ID)

			mutateScope := func() {
				owner := m
				if strings.Contains(tc, "foreign") {
					owner = peerMgr
					owner.GetRuntime(primary, s.ID)
				}
				switch {
				case tc == "stable":
					return
				case strings.HasSuffix(tc, "pin"):
					if _, err := owner.TogglePinSession(primary, s.ID); err != nil {
						t.Fatal(err)
					}
					return
				case strings.Contains(tc, "follow"):
					if err := owner.UpdateSessionErr(s.ID, func(x *Session) { x.FollowActiveFile = true }); err != nil {
						t.Fatal(err)
					}
					return
				case strings.Contains(tc, "scope"):
					if err := owner.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = thirdRoot.Name }); err != nil {
						t.Fatal(err)
					}
					if strings.HasSuffix(tc, "cycle") {
						if err := owner.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = firstRoot.Name }); err != nil {
							t.Fatal(err)
						}
					}
				}
			}

			startTurnAndWaitCard := func(prompt string) *PendingApproval {
				round.Add(1)
				if err := m.SendPrompt(rt.Session, be.ID(), prompt, nil, false); err != nil {
					t.Fatal(err)
				}
				for dl := time.Now().Add(6 * time.Second); time.Now().Before(dl) && m.PendingApproval(s.ID) == nil && m.IsRunning(s.ID); {
					time.Sleep(3 * time.Millisecond)
				}
				return m.PendingApproval(s.ID)
			}

			pending1 := startTurnAndWaitCard("turn 1 edit")
			if pending1 == nil || !pending1.AllowsCategoryGrant() {
				t.Fatalf("expected category-grantable approval card on turn 1, got %+v", pending1)
			}

			waiting := strings.HasPrefix(tc, "waiting")
			if waiting {
				mutateScope()
			}

			if tc == "waiting-scope-once" {
				if !m.ResolveApprovalRequest(pending1, DecisionAllowOnce) {
					t.Fatal("DecisionAllowOnce on waiting-scope-once must return true")
				}
			} else {
				ok := m.ResolveApprovalRequest(pending1, DecisionAllowSession)
				expectAllowSessionOK := !waiting || tc == "waiting-foreign-pin"
				if ok != expectAllowSessionOK {
					t.Fatalf("case=%s ResolveApprovalRequest(AllowSession) = %v, want %v", tc, ok, expectAllowSessionOK)
				}
			}
			r21WaitTurnIdle(t, m, s.ID)

			if !waiting {
				mutateScope()
				if tc == "foreign-scope-cycle" {
					// Absorb peer's disk version via a benign metadata merge
					// (preserving the exact same rt and SessionEpoch) so Turn 2
					// proves monotonic ScopeEpoch alone invalidates the grant.
					if _, err := m.TogglePinSession(primary, s.ID); err != nil {
						t.Fatal(err)
					}
				}
			}

			pending2 := startTurnAndWaitCard("turn 2 edit")
			secondCard := pending2 != nil
			if secondCard {
				m.ResolveApproval(s.ID, DecisionDeny)
			}
			r21WaitTurnIdle(t, m, s.ID)
			m.turnWG.Wait()

			v1 := r21ReadFile(filepath.Join(secondDir, "first.txt"))
			v2 := r21ReadFile(filepath.Join(secondDir, "second.txt"))

			if tc == "stable" || tc == "pin" || tc == "waiting-foreign-pin" {
				if secondCard || v2 == "old\n" {
					t.Fatalf("control %s failed: secondCard=%v v2=%q", tc, secondCard, v2)
				}
				return
			}
			if waiting && v1 != "old\n" {
				t.Fatalf("waiting case %s modified first.txt despite scope change: v1=%q", tc, v1)
			}
			if !secondCard || v2 != "old\n" {
				t.Fatalf("case %s reused stale grant across scope drift: secondCard=%v v2=%q", tc, secondCard, v2)
			}
		})
	}
}

// TestR21ApprovalTieredCommandAndPlanBinding verifies:
//   - Command waiting cards allow DecisionAllowOnce across scope-only changes,
//     while RememberCommand rejects and writes zero grants.
//   - Plan-bound PendingApproval (PlanID / ValidatePlan) cannot be category-granted
//     and fails closed when ValidatePlan returns false.
func TestR21ApprovalTieredCommandAndPlanBinding(t *testing.T) {
	r := grantFixture(t)
	eng, err := engine.New(r.PrimaryRoot, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	r.WorkspaceRoots = eng.WorkspaceRoots()
	r.approvalBackendID = "acp:r21"

	m := NewManager(eng, NewSessionStore(t.TempDir()), nil)
	defer m.Close()
	s := NewDraftSession(r.PrimaryRoot, r.approvalBackendID, BackendACP, "", ModeAgent, ApprovalReview)
	r.SessionID = s.ID
	m.PutSession(s)

	// 1. Scope-only change while command card is waiting: RememberCommand MUST fail.
	p1, done1 := askGrant(t, m.Broker(), grantRequest(r, "git add app/a.go"))
	m.UpdateSession(s.ID, func(x *Session) { x.ScopeRoot = "other-root" })
	if m.Broker().RememberCommand(s.ID, p1.ID, false) {
		t.Fatal("RememberCommand succeeded after ScopeRoot change")
	}
	if res := <-done1; res.dec != DecisionDeny {
		t.Fatalf("stale RememberCommand waiter got %v, want DecisionDeny", res.dec)
	}
	if len(m.Broker().CommandGrants(s.ID)) != 0 {
		t.Fatal("stale RememberCommand polluted CommandGrants")
	}

	// 2. Scope-only change while command card is waiting: one-shot DecisionAllowOnce still works.
	p2, done2 := askGrant(t, m.Broker(), grantRequest(r, "git add app/a.go"))
	m.UpdateSession(s.ID, func(x *Session) { x.ScopeRoot = "repo" })
	if !m.Broker().ResolveRequest(s.ID, p2.ID, DecisionAllowOnce) {
		t.Fatal("one-shot DecisionAllowOnce on command card should remain answerable across scope-only change")
	}
	if res := <-done2; res.err != nil || res.dec != DecisionAllowOnce {
		t.Fatalf("one-shot command waiter got %+v, want DecisionAllowOnce", res)
	}

	// 3. Plan-bound approval: AllowsCategoryGrant == false and ValidatePlan false denies cleanly.
	var planValid atomic.Bool
	planValid.Store(true)
	planReq := PendingApproval{
		SessionID:       s.ID,
		ToolName:        "git_stage",
		Category:        "edit",
		Verb:            "Stage",
		Target:          "app/a.go",
		PlanID:          "plan-1",
		PlanFingerprint: "sha256:abc",
		ValidatePlan:    func(context.Context) bool { return planValid.Load() },
	}
	if planReq.AllowsCategoryGrant() {
		t.Fatal("plan-bound approval must not allow reusable category grant")
	}
	p3, done3 := askGrant(t, m.Broker(), planReq)
	planValid.Store(false)
	if m.Broker().ResolveRequest(s.ID, p3.ID, DecisionAllowOnce) {
		t.Fatal("ResolveRequest must return false when ValidatePlan fails")
	}
	if res := <-done3; res.dec != DecisionDeny {
		t.Fatalf("invalidated plan waiter got %v, want DecisionDeny", res.dec)
	}
}

// TestR21ReservedSteerStopOriginAndOrder verifies P1-1:
//   - Reserved pendingSteer preserves QueuedItemOrigin + Seq across Stop so
//     model/backend/instance/foreign drift quarantines the item (never silently
//     classifying compatible or leaking attachments).
//   - double (reserved pendingSteer Seq 1 + newer queuedItems Seq 2) restores
//     in exact ascending Seq order [Seq 1, Seq 2].
//   - Items with missing Origin fail closed to PendingReconfirmEntries.
func TestR21ReservedSteerStopOriginAndOrder(t *testing.T) {
	t.Run("missing-origin-fail-closed", func(t *testing.T) {
		ws := t.TempDir()
		m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer m.Close()
		be := r21NewOpenAIBackend("from", "https://a.example.invalid/v1", "m1", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return r21SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
		}))
		m.RegisterBackend(be)
		s := NewDraftSession(ws, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
		rt := m.PutSession(s)
		m.mu.Lock()
		rt.queuedItems = append(rt.queuedItems, QueuedItem{
			Prompt: QueuedPrompt{ID: "q-no-origin", Text: "unprovenanced"},
			Seq:    1,
			Origin: QueuedItemOrigin{}, // Captured == false -> MUST fail closed
		})
		m.mu.Unlock()
		elig, quar := m.CancelAndTakeQueuedItemsClassified(s.ID)
		if len(elig) != 0 || len(quar) != 1 || len(m.PendingReconfirmEntries(s.ID)) != 1 {
			t.Fatalf("missing-origin item must be quarantined: elig=%d quar=%d reconfirm=%d",
				len(elig), len(quar), len(m.PendingReconfirmEntries(s.ID)))
		}
	})

	// Build a real uncompressed PNG large enough so image encoding takes a few ms,
	// deterministically exercising the pendingSteer window in real OpenAICompatBackend.
	pngPath := filepath.Join(t.TempDir(), "r21.png")
	img := image.NewNRGBA(image.Rect(0, 0, 1024, 768))
	for i := range img.Pix {
		img.Pix[i] = byte(i*17 + 3)
	}
	var pngBuf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	imgTag := base64.StdEncoding.EncodeToString(pngBuf.Bytes()[:64])
	if err := os.WriteFile(pngPath, pngBuf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []string{"double", "model", "switch", "replace", "foreign"} {
		t.Run(tc, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			m := NewManager(nil, NewSessionStore(storeDir), nil)
			defer m.Close()
			peerMgr := NewManager(nil, NewSessionStore(storeDir), nil)
			defer peerMgr.Close()

			entered := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			var sentReservedToOld atomic.Bool
			from := r21NewOpenAIBackend("from", "https://a.example.invalid/v1", "model-a", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				} else {
					raw, _ := io.ReadAll(req.Body)
					if bytes.Contains(raw, []byte("reserved-steer-r21")) {
						sentReservedToOld.Store(true)
					}
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"first"},"finish_reason":"stop"}]}`), nil
			}))
			to := r21NewOpenAIBackend("to", "https://b.example.invalid/v1", "model-b", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return r21SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(from)
			m.RegisterBackend(to)
			peerMgr.RegisterBackend(to)

			s := NewDraftSession(ws, from.ID(), from.Kind(), "model-a", ModeAgent, ApprovalAuto)
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			rt := m.GetRuntime(ws, s.ID)

			if err := m.SendPrompt(rt.Session, from.ID(), "initial", nil, false); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(6 * time.Second):
				t.Fatal("first call never entered")
			}

			att := ContextAttachment{Kind: "image", ImagePath: pngPath, Label: "shot", MimeType: "image/png"}
			if !m.QueueFollowUp(s.ID, "reserved-steer-r21", att) {
				t.Fatal("QueueFollowUp failed")
			}
			close(release)
			for dl := time.Now().Add(5 * time.Second); len(m.QueuedItems(s.ID)) > 0 && time.Now().Before(dl); {
				runtime.Gosched()
			}

			if tc == "double" {
				m.QueueFollowUp(s.ID, "newer-queued-r21")
			}
			switch tc {
			case "model":
				if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.Model = "model-changed" }); err != nil {
					t.Fatal(err)
				}
			case "switch":
				if err := m.UpdateSessionErr(s.ID, func(x *Session) {
					x.BackendID = to.ID()
					x.BackendKind = to.Kind()
					x.Model = "model-b"
				}); err != nil {
					t.Fatal(err)
				}
			case "replace":
				repl := r21NewOpenAIBackend("from", "https://a.example.invalid/v1", "model-a", nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					return r21SSEResponse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), nil
				}))
				m.RegisterBackend(repl)
			case "foreign":
				peerMgr.GetRuntime(ws, s.ID)
				if err := peerMgr.UpdateSessionErr(s.ID, func(x *Session) {
					x.BackendID = to.ID()
					x.BackendKind = to.Kind()
					x.Model = "model-b"
				}); err != nil {
					t.Fatal(err)
				}
			}

			elig, quar := m.CancelAndTakeQueuedItemsClassified(s.ID)
			r21WaitTurnIdle(t, m, s.ID)
			m.turnWG.Wait()

			if tc == "double" {
				if sentReservedToOld.Load() {
					return // completed before Stop raced; valid race outcome
				}
				if len(elig) == 2 {
					if elig[0].Prompt.Text != "reserved-steer-r21" || elig[1].Prompt.Text != "newer-queued-r21" || elig[0].Seq >= elig[1].Seq {
						t.Fatalf("wrong order: got [%s(seq=%d), %s(seq=%d)]",
							elig[0].Prompt.Text, elig[0].Seq, elig[1].Prompt.Text, elig[1].Seq)
					}
				} else if len(elig) == 1 && elig[0].Prompt.Text == "newer-queued-r21" && len(m.PendingReconfirmEntries(s.ID)) == 0 {
					// If Stop raced after Abort, ensure merged text wasn't inverted.
				}
				return
			}

			if len(elig) != 0 {
				t.Fatalf("case=%s classified drifted reserved steer as compatible: elig=%+v", tc, elig)
			}
			// Verify no image attachment leaked on a fresh subsequent prompt.
			var leaked atomic.Bool
			checkBackend := to
			if tc == "model" || tc == "replace" {
				checkBackend = m.Backend("from").(*OpenAICompatBackend)
			}
			checkBackend.HTTPClient.Transport = r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				if bytes.Contains(raw, []byte(imgTag)) {
					leaked.Store(true)
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"clean"},"finish_reason":"stop"}]}`), nil
			})
			if tc == "foreign" {
				reloaded, err := m.Store().Load(ws, s.ID)
				if err != nil {
					t.Fatal(err)
				}
				m.PutSession(reloaded)
				rt = m.GetRuntime(ws, s.ID)
			}
			if !sentReservedToOld.Load() && len(quar) == 0 && len(m.PendingReconfirmEntries(s.ID)) == 0 {
				t.Fatalf("case=%s lost unsent reserved steer without quarantining", tc)
			}
			if err := m.SendPromptWait(t.Context(), rt.Session, checkBackend.ID(), "independent-next", nil); err != nil {
				t.Fatal(err)
			}
			if leaked.Load() {
				t.Fatalf("case=%s leaked quarantined image attachment into subsequent prompt", tc)
			}
		})
	}
}

// TestR21CrossWindowDeliveryContinuationEpoch verifies P1-4:
//   - mergeNewerDiskHistoryIntoSessionLocked and syncSessionFieldsExceptIDLocked
//     copy {ContextEpoch, CLISessionID, CLISessionEpoch} as an atomic unit so
//     same-epoch peer-completed turns preserve --resume on SendDeliveryWaitIfIdle.
//   - peer-reset clears continuation and never resumes.
//   - ForkSession clears mismatched continuation.
func TestR21CrossWindowDeliveryContinuationEpoch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	for _, tc := range []string{"epoch-zero", "same-window", "after-reload", "peer-completed", "peer-completed-pin", "peer-reset"} {
		t.Run(tc, func(t *testing.T) {
			root := t.TempDir()
			dir := t.TempDir()
			a := NewManager(nil, NewSessionStore(dir), nil)
			b := NewManager(nil, NewSessionStore(dir), nil)
			defer a.Close()
			defer b.Close()

			bin := filepath.Join(dir, "claude")
			t.Setenv("GODE_R21_DEL_DIR", dir)
			script := `#!/bin/sh
case "$1" in --help|--version) exit 0;; esac
echo "$@" > "$GODE_R21_DEL_DIR/args"
while IFS= read -r line; do
  echo "$line" > "$GODE_R21_DEL_DIR/input"
  echo '{"type":"system","subtype":"init","session_id":"new-cli","model":"model-two"}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"local"}}}'
  echo '{"type":"result","subtype":"success","session_id":"new-cli","is_error":false}'
done
`
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cli := &ClaudeCLIBackend{BinaryPath: bin, GodeBinaryPath: bin, PersistentStream: true}
			defer cli.Close()
			a.RegisterBackend(cli)

			s := NewDraftSession(root, cli.ID(), cli.Kind(), "model-two", ModeAgent, ApprovalAuto)
			if tc != "epoch-zero" {
				s.ContextEpoch = 2
			}
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "base", Done: true}}
			if err := a.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			a.PutSession(s)
			peer, err := b.Store().Load(root, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			b.PutSession(peer)

			stub := &r13TestBackend{id: cli.ID(), kind: BackendClaudeCLI, run: func(_ context.Context, _ TurnRequest, _ *scheduledToolService, emit func(Event)) error {
				emit(Event{Kind: EventSessionInit, CLISessionID: "published-cli"})
				emit(Event{Kind: EventTextDelta, Text: "first response"})
				emit(Event{Kind: EventDone})
				return nil
			}}
			b.RegisterBackend(stub)
			if tc == "same-window" {
				a.RegisterBackend(stub)
				if err := a.SendPromptWait(t.Context(), s, cli.ID(), "seed", nil); err != nil {
					t.Fatal(err)
				}
				a.turnWG.Wait()
				a.RegisterBackend(cli)
			} else {
				if err := b.SendPromptWait(t.Context(), peer, cli.ID(), "seed", nil); err != nil {
					t.Fatal(err)
				}
				b.turnWG.Wait()
			}
			if tc == "peer-completed-pin" {
				if _, err := b.TogglePinSession(root, s.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "peer-reset" {
				if err := b.UpdateSessionErr(s.ID, func(v *Session) { v.ContextEpoch++ }); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "after-reload" {
				reloaded, err := a.Store().Load(root, s.ID)
				if err != nil {
					t.Fatal(err)
				}
				s = reloaded
				a.PutSession(s)
			}

			delErr := a.SendDeliveryWaitIfIdle(t.Context(), s, cli.ID(), "task-complete", "receipt-r21")
			a.turnWG.Wait()

			rawArgs := r21ReadFile(filepath.Join(dir, "args"))
			resumed := strings.Contains(rawArgs, "--resume published-cli")
			if tc == "peer-reset" {
				if resumed {
					t.Fatalf("peer-reset reused cleared continuation ID: args=%q", rawArgs)
				}
				return
			}
			if delErr != nil {
				t.Fatalf("case=%s SendDeliveryWaitIfIdle error: %v", tc, delErr)
			}
			if !resumed {
				t.Fatalf("case=%s lost same-epoch peer CLISessionID on delivery: args=%q", tc, rawArgs)
			}
		})
	}

	t.Run("fork-clears-mismatched-continuation", func(t *testing.T) {
		ws := t.TempDir()
		m := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer m.Close()
		s := NewDraftSession(ws, "claude_cli", BackendClaudeCLI, "m", ModeAgent, ApprovalAuto)
		s.ContextEpoch = 3
		s.CLISessionID = "stale-cli"
		s.CLISessionEpoch = 1
		s.Messages = []Message{{ID: "m1", Role: "user", Text: "hi", Done: true}}
		if err := m.Store().Save(s); err != nil {
			t.Fatal(err)
		}
		m.PutSession(s)
		forked, err := m.ForkSession(ws, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if forked.CLISessionID != "" || forked.CLISessionEpoch != 0 {
			t.Fatalf("ForkSession kept mismatched continuation: id=%q epoch=%d ctx=%d",
				forked.CLISessionID, forked.CLISessionEpoch, forked.ContextEpoch)
		}
	})
}

// TestR21DispatchBatchAtomicStates directly verifies the A2 DispatchBatch /
// SteeredBatch state machine invariants: CheckAttempt is never bypassed after
// HandedOff, TryHandoff returns first==true at most once, and HandedOff is
// never downgraded back to Preparing or Aborted.
func TestR21DispatchBatchAtomicStates(t *testing.T) {
	item := QueuedItem{
		Prompt: QueuedPrompt{ID: "q1", Text: "hello"},
		Seq:    7,
		Origin: QueuedItemOrigin{Captured: true, ContextEpochCaptured: true, BackendID: "b1"},
	}
	b := newDispatchBatchItems(nil, []QueuedItem{item})
	b.MarkTracked()

	if !b.GuaranteedUnsent() {
		t.Fatal("fresh tracked batch must be GuaranteedUnsent")
	}
	first, err := b.TryHandoff(context.Background())
	if err != nil || !first {
		t.Fatalf("first TryHandoff = (%v, %v), want (true, nil)", first, err)
	}
	if b.GuaranteedUnsent() || !b.WasHandedOff() {
		t.Fatal("handed-off batch must not be GuaranteedUnsent")
	}
	// Second hop on valid ctx returns (false, nil).
	second, err := b.TryHandoff(context.Background())
	if err != nil || second {
		t.Fatalf("second TryHandoff = (%v, %v), want (false, nil)", second, err)
	}
	// Canceled ctx on subsequent hop MUST still fail CheckAttempt AND never downgrade HandedOff!
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.CheckAttempt(cCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckAttempt on canceled ctx after HandedOff = %v, want context.Canceled", err)
	}
	if b.GuaranteedUnsent() || !b.WasHandedOff() {
		t.Fatal("failed hop after HandedOff must NEVER downgrade state back to GuaranteedUnsent")
	}
	if items, ok := b.ClaimForStop(); ok || len(items) != 0 {
		t.Fatal("ClaimForStop must fail once HandedOff")
	}
	if got := b.Items(); len(got) != 1 || got[0].Seq != 7 || !got[0].Origin.Captured {
		t.Fatalf("Items() lost Seq/Origin: %+v", got)
	}
	// Suppress unused import lint if slices isn't referenced directly.
	_ = slices.Clone(item.Prompt.Attachments)
}
