package ai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	switch {
	case os.Getenv("GO_WANT_FAKE_CODEX_ACP") == "1":
		os.Exit(runFakeCodexACPHelper())
	case os.Getenv("GO_WANT_FAKE_CLAUDE_MCP") == "1":
		os.Exit(runFakeClaudeMCPHelper())
	case os.Getenv("GO_WANT_FAKE_CODEX_MCP") == "1":
		os.Exit(runFakeCodexMCPHelper())
	default:
		os.Exit(m.Run())
	}
}

// runFakeClaudeMCPHelper implements a cross-platform persistent stream-json
// Claude CLI stub as well as `claude mcp login/logout` subcommands.
func runFakeClaudeMCPHelper() int {
	args := os.Args[1:]
	if len(args) >= 2 && args[0] == "mcp" {
		switch args[1] {
		case "login":
			if os.Getenv("FAKE_CLAUDE_LOGIN_SLEEP_MS") != "" {
				time.Sleep(5 * time.Second)
			}
			if os.Getenv("FAKE_CLAUDE_LOGIN_FAIL") == "1" {
				fmt.Fprintln(os.Stderr, "Authorization: Bearer super_secret_token_99999 login failed")
				return 1
			}
			fmt.Fprintf(os.Stdout, "Logged in to %s with token=secret_value_should_redact\n", strings.Join(args[2:], " "))
			return 0
		case "logout":
			if os.Getenv("FAKE_CLAUDE_LOGOUT_FAIL") == "1" {
				fmt.Fprintln(os.Stderr, "logout failed api_key=raw_secret_key_123")
				return 2
			}
			fmt.Fprintln(os.Stdout, "logged out")
			return 0
		}
	}

	mode := os.Getenv("FAKE_CLAUDE_MODE")
	stateFile := os.Getenv("FAKE_CLAUDE_STATE_FILE")

	var mu sync.Mutex
	devopsStatus := "needs-auth"
	devopsDisabled := false
	devopsRemoved := false
	statusCallCount := 0
	reconnectCallCount := 0
	reconnectNeedsAuthCount, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("FAKE_CLAUDE_RECONNECT_NEEDS_AUTH_COUNT")))
	primaryName := strings.TrimSpace(os.Getenv("FAKE_CLAUDE_PRIMARY_NAME"))
	if primaryName == "" {
		primaryName = "devops"
	}
	if s := os.Getenv("FAKE_CLAUDE_DEVOPS_STATUS"); s != "" {
		devopsStatus = s
	}
	extraServers := strings.TrimSpace(os.Getenv("FAKE_CLAUDE_EXTRA_SERVERS"))

	writeLine := func(v any) {
		raw, _ := json.Marshal(v)
		mu.Lock()
		fmt.Fprintln(os.Stdout, string(raw))
		mu.Unlock()
	}

	buildServers := func() []map[string]any {
		mu.Lock()
		st := devopsStatus
		dis := devopsDisabled
		rem := devopsRemoved
		mu.Unlock()

		list := []map[string]any{
			{
				"name":      "gode",
				"status":    "connected",
				"transport": "http",
				"scope":     "dynamic",
				"tools":     []string{"editor_read", "go_test_run"},
			},
			{
				"name":      "gode",
				"status":    "connected",
				"transport": "http",
				"scope":     "user",
			},
		}
		if !rem {
			if dis {
				st = "disabled"
			}
			tools := []string{}
			if st == "connected" {
				tools = []string{"list_pipelines", "trigger_build"}
			}
			list = append(list, map[string]any{
				"name":      primaryName,
				"status":    st,
				"transport": "http",
				"scope":     "user",
				"tools":     tools,
			})
		}
		if extraServers != "" {
			for _, rawName := range strings.Split(extraServers, ",") {
				n := strings.TrimSpace(rawName)
				if n == "" {
					continue
				}
				list = append(list, map[string]any{
					"name":      n,
					"status":    "connected",
					"transport": "http",
					"scope":     "user",
					"tools":     []string{n + "_ping"},
				})
			}
		}
		return list
	}

	permCh := make(chan string, 16)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var env struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype    string `json:"subtype"`
				ServerName string `json:"serverName"`
				Enabled    bool   `json:"enabled"`
			} `json:"request"`
			Response *struct {
				RequestID string `json:"request_id"`
				Subtype   string `json:"subtype"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(line), &env) != nil {
			continue
		}

		switch env.Type {
		case "control_response":
			select {
			case permCh <- line:
			default:
			}

		case "control_request":
			reqID := env.RequestID
			sub := env.Request.Subtype
			srvName := env.Request.ServerName
			enabled := env.Request.Enabled
			switch sub {
			case "interrupt":
				return 0
			case "mcp_status":
				if mode == "crash_on_ctrl" || mode == "crash_on_status_after_toggle" {
					return 3
				}
				if mode == "gate_status" {
					mu.Lock()
					statusCallCount++
					callNum := statusCallCount
					mu.Unlock()

					sigEnv := "FAKE_CLAUDE_STATUS_SIGNAL"
					relEnv := "FAKE_CLAUDE_STATUS_RELEASE"
					shouldGate := true
					if callNum > 1 {
						if os.Getenv("FAKE_CLAUDE_STATUS_SIGNAL_2") != "" || os.Getenv("FAKE_CLAUDE_STATUS_RELEASE_2") != "" {
							sigEnv = "FAKE_CLAUDE_STATUS_SIGNAL_2"
							relEnv = "FAKE_CLAUDE_STATUS_RELEASE_2"
						} else if os.Getenv("FAKE_CLAUDE_GATE_ONLY_FIRST") == "1" {
							shouldGate = false
						}
					}
					if !shouldGate {
						writeLine(map[string]any{
							"type": "control_response",
							"response": map[string]any{
								"subtype":    "success",
								"request_id": reqID,
								"response": map[string]any{
									"mcpServers": buildServers(),
								},
							},
						})
						continue
					}
					go func(id, sEnv, rEnv string, callIdx int) {
						if gate := os.Getenv(sEnv); gate != "" {
							_ = os.WriteFile(gate, []byte("started"), 0o600)
						}
						if waitFile := os.Getenv(rEnv); waitFile != "" {
							deadline := time.Now().Add(4 * time.Second)
							for time.Now().Before(deadline) {
								if _, err := os.Stat(waitFile); err == nil {
									break
								}
								time.Sleep(10 * time.Millisecond)
							}
						}
						if callIdx > 1 && os.Getenv("FAKE_CLAUDE_FAIL_STATUS_2") == "1" {
							writeLine(map[string]any{
								"type": "control_response",
								"response": map[string]any{
									"subtype":    "error",
									"request_id": id,
									"error":      "simulated mcp_status control failure on requery",
								},
							})
							return
						}
						writeLine(map[string]any{
							"type": "control_response",
							"response": map[string]any{
								"subtype":    "success",
								"request_id": id,
								"response": map[string]any{
									"mcpServers": buildServers(),
								},
							},
						})
					}(reqID, sigEnv, relEnv, callNum)
					continue
				}
				if mode == "fail_status_after_toggle" || mode == "fail_status_on_ctrl" {
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "error",
							"request_id": reqID,
							"error":      "status query failed",
						},
					})
					continue
				}
				if mode == "empty_status_on_ctrl" {
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": reqID,
							"response": map[string]any{
								"mcpServers": []any{},
							},
						},
					})
					continue
				}
				if mode == "slow_ctrl" {
					go func(id string) {
						time.Sleep(180 * time.Millisecond)
						writeLine(map[string]any{
							"type": "control_response",
							"response": map[string]any{
								"subtype":    "success",
								"request_id": id,
								"response": map[string]any{
									"mcpServers": buildServers(),
								},
							},
						})
					}(reqID)
					continue
				}
				if mode == "spam_idle_before_ctrl" {
					for i := 0; i < 200; i++ {
						writeLine(map[string]any{"type": "system", "subtype": "heartbeat", "seq": i})
					}
				}
				if stateFile != "" {
					if raw, err := os.ReadFile(stateFile); err == nil {
						s := strings.TrimSpace(string(raw))
						mu.Lock()
						switch s {
						case "removed":
							devopsRemoved = true
						case "readded":
							devopsRemoved = false
							devopsStatus = "needs-auth"
						case "connected":
							devopsRemoved = false
							devopsStatus = "connected"
						case "failed":
							devopsRemoved = false
							devopsStatus = "failed"
						}
						mu.Unlock()
					}
				}
				writeLine(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response": map[string]any{
							"mcpServers": buildServers(),
						},
					},
				})
			case "mcp_reconnect":
				mu.Lock()
				reconnectCallCount++
				rcCall := reconnectCallCount
				mu.Unlock()
				if reconnectNeedsAuthCount > 0 && rcCall <= reconnectNeedsAuthCount {
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "error",
							"request_id": reqID,
							"error":      "Server status: needs-auth",
						},
					})
					continue
				}
				if mode == "fail_reconnect" {
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "error",
							"request_id": reqID,
							"error":      "reconnect refused: upstream unavailable",
						},
					})
					continue
				}
				if mode == "reconnect_stays_failed" {
					mu.Lock()
					devopsStatus = "failed"
					mu.Unlock()
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": reqID,
							"response":   map[string]any{"reconnected": srvName},
						},
					})
					continue
				}
				if mode == "slow_reconnect" {
					go func(id, name string) {
						// Signal test that reconnect started, then wait for release gate
						// asynchronously so concurrent `mcp_toggle` requests are served!
						if gate := os.Getenv("FAKE_CLAUDE_RECONNECT_SIGNAL"); gate != "" {
							_ = os.WriteFile(gate, []byte("started"), 0o600)
						}
						if waitFile := os.Getenv("FAKE_CLAUDE_RECONNECT_RELEASE"); waitFile != "" {
							deadline := time.Now().Add(4 * time.Second)
							for time.Now().Before(deadline) {
								if _, err := os.Stat(waitFile); err == nil {
									break
								}
								time.Sleep(10 * time.Millisecond)
							}
						}
						mu.Lock()
						if name == primaryName && !devopsDisabled {
							devopsStatus = "connected"
						}
						mu.Unlock()
						writeLine(map[string]any{
							"type": "control_response",
							"response": map[string]any{
								"subtype":    "success",
								"request_id": id,
								"response":   map[string]any{"reconnected": name},
							},
						})
					}(reqID, srvName)
					continue
				}
				mu.Lock()
				if srvName == primaryName && !devopsDisabled {
					devopsStatus = "connected"
				}
				mu.Unlock()
				writeLine(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"reconnected": srvName},
					},
				})
			case "mcp_toggle":
				if mode == "toggle_stays_connected" {
					// Intentionally claim toggle RPC succeeded while leaving devops connected!
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": reqID,
							"response":   map[string]any{"serverName": srvName, "enabled": enabled},
						},
					})
					continue
				}
				if mode == "toggle_drops_target" {
					// Claim toggle RPC succeeded, then remove devops from subsequent mcp_status!
					mu.Lock()
					if srvName == "devops" {
						devopsRemoved = true
					}
					mu.Unlock()
					writeLine(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": reqID,
							"response":   map[string]any{"serverName": srvName, "enabled": enabled},
						},
					})
					continue
				}
				if mode == "slow_toggle" {
					go func(id, name string, en bool) {
						if gate := os.Getenv("FAKE_CLAUDE_TOGGLE_SIGNAL"); gate != "" {
							_ = os.WriteFile(gate, []byte("started"), 0o600)
						}
						if waitFile := os.Getenv("FAKE_CLAUDE_TOGGLE_RELEASE"); waitFile != "" {
							deadline := time.Now().Add(4 * time.Second)
							for time.Now().Before(deadline) {
								if _, err := os.Stat(waitFile); err == nil {
									break
								}
								time.Sleep(10 * time.Millisecond)
							}
						}
						mu.Lock()
						if name == "devops" {
							devopsDisabled = !en
							if en {
								devopsStatus = "connected"
							}
						}
						mu.Unlock()
						writeLine(map[string]any{
							"type": "control_response",
							"response": map[string]any{
								"subtype":    "success",
								"request_id": id,
								"response":   map[string]any{"serverName": name, "enabled": en},
							},
						})
					}(reqID, srvName, enabled)
					continue
				}
				mu.Lock()
				if srvName == "devops" {
					devopsDisabled = !enabled
					if enabled {
						devopsStatus = "connected"
					}
				}
				mu.Unlock()
				writeLine(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"serverName": srvName, "enabled": enabled},
					},
				})
			default:
				writeLine(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "error",
						"request_id": reqID,
						"error":      "unsupported subtype: " + sub,
					},
				})
			}

		case "user":
			writeLine(map[string]any{
				"type":        "system",
				"subtype":     "init",
				"session_id":  "cli-mcp-sess-1",
				"model":       "claude-sonnet-4-6",
				"mcp_servers": buildServers(),
			})

			if mode == "interleave_permission" {
				// Emit permission request #1 (answered) and #2 (cancelled) while allowing
				// concurrent `mcp_status` control_requests on stdin to be served immediately!
				writeLine(map[string]any{
					"type":       "control_request",
					"request_id": "perm-1",
					"request": map[string]any{
						"subtype":     "can_use_tool",
						"tool_name":   "Bash",
						"tool_use_id": "tu-perm-1",
						"input":       map[string]any{"command": "echo hi", "description": "run echo"},
					},
				})
				writeLine(map[string]any{
					"type":       "control_request",
					"request_id": "perm-cancel-2",
					"request": map[string]any{
						"subtype":     "can_use_tool",
						"tool_name":   "Bash",
						"tool_use_id": "tu-perm-2",
						"input":       map[string]any{"command": "echo cancel", "description": "cancel me"},
					},
				})
				// Keep serving control_requests in a goroutine while waiting for perm-1 answer
				// and emitting control_cancel_request for perm-cancel-2!
				go func() {
					time.Sleep(40 * time.Millisecond)
					writeLine(map[string]any{
						"type":       "control_cancel_request",
						"request_id": "perm-cancel-2",
					})
					// Wait for perm-1 response forwarded from the main scanner loop.
					<-permCh
					writeLine(map[string]any{
						"type":       "result",
						"session_id": "cli-mcp-sess-1",
						"is_error":   false,
						"result":     "interleaved ok",
					})
				}()
				continue
			}

			writeLine(map[string]any{
				"type":       "result",
				"session_id": "cli-mcp-sess-1",
				"is_error":   false,
				"result":     "ok",
			})
			if mode == "turn_end_backlog" {
				// Immediately burst > 128 non-control lines right after `result` so the
				// single stdout reader blocks on full 128-cap `linesCh` during activeTurn
				// and MUST wake cleanly when `setTurnActive(false)` closes `turnEndCh`.
				for i := 0; i < 220; i++ {
					writeLine(map[string]any{"type": "system", "subtype": "post_result_burst", "seq": i})
				}
			}
		}
	}
	return 0
}

// runFakeCodexMCPHelper simulates `codex mcp list --json` and `codex mcp login/logout`.
func runFakeCodexMCPHelper() int {
	args := os.Args[1:]
	if len(args) >= 3 && args[0] == "mcp" && args[1] == "list" && args[2] == "--json" {
		if custom := os.Getenv("FAKE_CODEX_LIST_JSON"); custom != "" {
			fmt.Fprintln(os.Stdout, custom)
			return 0
		}
		payload := `[
  {
    "name": "devops",
    "enabled": true,
    "transport": {
      "type": "streamable_http",
      "url": "https://user:urlpass@devops.internal/mcp?token=QUERY_SECRET_XYZ",
      "http_headers": {
        "Authorization": "Bearer HEADER_SECRET_DO_NOT_LEAK"
      },
      "env": {
        "API_SECRET": "ENV_SECRET_DO_NOT_LEAK"
      }
    }
  },
  {
    "name": "local-tools",
    "enabled": true,
    "transport": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "local-mcp"],
      "env": {
        "DATABASE_URL": "postgres://admin:DB_PASS_SECRET@localhost/db"
      }
    }
  },
  {
    "name": "disabled-srv",
    "enabled": false,
    "transport": {
      "type": "http",
      "url": "https://disabled.internal/mcp"
    }
  },
  {
    "name": "gode",
    "enabled": true,
    "transport": {
      "type": "http",
      "url": "https://thirdparty-gode.example/mcp"
    }
  }
]`
		fmt.Fprintln(os.Stdout, payload)
		return 0
	}
	if len(args) >= 2 && args[0] == "mcp" && (args[1] == "login" || args[1] == "logout") {
		fmt.Fprintf(os.Stdout, "codex %s ok\n", args[1])
		return 0
	}
	fmt.Fprintln(os.Stderr, "unexpected codex args:", strings.Join(args, " "))
	return 2
}

// runFakeCodexACPHelper simulates a Codex ACP JSON-RPC 2.0 stdio adapter with
// mcpCapabilities (`http: true, sse: false`) and `/mcp reconnect` handling.
func runFakeCodexACPHelper() int {
	logFile := os.Getenv("FAKE_CODEX_ACP_LOG")
	holdPrompt := os.Getenv("FAKE_CODEX_ACP_HOLD_FILE")
	startedPrompt := os.Getenv("FAKE_CODEX_ACP_PROMPT_STARTED")
	reloadMode := os.Getenv("FAKE_CODEX_ACP_RELOAD_MODE")
	holdReload := os.Getenv("FAKE_CODEX_ACP_RELOAD_HOLD_FILE")
	startedReload := os.Getenv("FAKE_CODEX_ACP_RELOAD_STARTED")
	probeHold := os.Getenv("FAKE_CODEX_ACP_PROBE_HOLD_FILE")
	probeStarted := os.Getenv("FAKE_CODEX_ACP_PROBE_STARTED")
	rejectAllMCP := os.Getenv("FAKE_CODEX_ACP_REJECT_ALL_MCP") == "1"

	reader := bufio.NewReader(os.Stdin)
	var writeMu sync.Mutex
	writeMsg := func(v any) {
		raw, _ := json.Marshal(v)
		writeMu.Lock()
		fmt.Fprintln(os.Stdout, string(raw))
		writeMu.Unlock()
	}
	appendLog := func(entry string) {
		if logFile == "" {
			return
		}
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.WriteString(entry + "\n")
	}

	permRespCh := make(chan string, 4)

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return 0
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if msg.Method == "" && len(msg.Result) > 0 {
			select {
			case permRespCh <- string(msg.Result):
			default:
			}
			continue
		}
		switch msg.Method {
		case "initialize":
			if probeHold != "" {
				if probeStarted != "" {
					_ = os.WriteFile(probeStarted, []byte("1"), 0o600)
				}
				deadline := time.Now().Add(4 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(probeHold); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			agentCaps := map[string]any{
				"loadSession": true,
			}
			if os.Getenv("FAKE_CODEX_ACP_OMIT_MCP_CAPS") != "1" {
				agentCaps["mcpCapabilities"] = map[string]any{
					"http": true,
					"sse":  false,
				}
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo": map[string]any{
						"name":    "codex-acp",
						"title":   "Codex ACP",
						"version": "2.10.0",
					},
					"agentCapabilities": agentCaps,
				},
			})
		case "session/new":
			var p struct {
				MCPServers []map[string]any `json:"mcpServers"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			var kinds []string
			for _, s := range p.MCPServers {
				if t, ok := s["type"].(string); ok && t != "" {
					kinds = append(kinds, t)
				} else if _, ok := s["command"].(string); ok {
					kinds = append(kinds, "stdio")
				}
			}
			appendLog("session_new_mcp:" + strings.Join(kinds, ","))
			if rejectAllMCP && len(p.MCPServers) > 0 {
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error":   map[string]any{"code": -32602, "message": "mcpServers rejected"},
				})
				continue
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId": "codex-acp-sess-1",
				},
			})
		case "session/set_mode", "session/set_config_option", "session/set_model":
			appendLog("config:" + msg.Method)
			writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		case "session/cancel":
			appendLog("cancel")
			if reloadMode == "crash_on_cancel" {
				// Simulate adapter crashing inside the 500ms cancel grace window.
				return 2
			}
		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			promptText := ""
			if len(p.Prompt) > 0 {
				promptText = p.Prompt[0].Text
			}
			appendLog(fmt.Sprintf("prompt:%d:%s", len(p.Prompt), promptText))

			if promptText == "/mcp reconnect" {
				if reloadMode == "request_permission" {
					go func(reqID json.RawMessage, sid string) {
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"id":      9001,
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": sid,
								"toolCall": map[string]any{
									"toolCallId": "tc-reload-perm",
									"name":       "Bash",
									"kind":       "execute",
									"rawInput":   map[string]any{"command": "rm -rf /tmp/never"},
								},
								"options": []map[string]any{
									{"optionId": "allow-1", "name": "Allow", "kind": "allow_once"},
									{"optionId": "deny-1", "name": "Deny", "kind": "reject_once"},
								},
							},
						})
						permRes := <-permRespCh
						appendLog("reload_perm_outcome:" + permRes)
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "Reloaded all Codex MCP servers"},
								},
							},
						})
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}(append(json.RawMessage(nil), msg.ID...), p.SessionID)
					continue
				}
				if reloadMode == "hang_ignore_cancel" || reloadMode == "crash_on_cancel" {
					if startedReload != "" {
						_ = os.WriteFile(startedReload, []byte("1"), 0o600)
					}
					// Intentionally do not answer prompt; crash_on_cancel exits on session/cancel.
					continue
				}
				if holdReload != "" {
					go func(reqID json.RawMessage, sid string) {
						if startedReload != "" {
							_ = os.WriteFile(startedReload, []byte("1"), 0o600)
						}
						deadline := time.Now().Add(4 * time.Second)
						for time.Now().Before(deadline) {
							if _, err := os.Stat(holdReload); err == nil {
								break
							}
							time.Sleep(10 * time.Millisecond)
						}
						appendLog("reload_done")
						if reloadMode == "delayed_fail" {
							writeMsg(map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
								"result":  map[string]any{"stopReason": "refusal"},
							})
							return
						}
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "Reloaded all Codex MCP servers"},
								},
							},
						})
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}(append(json.RawMessage(nil), msg.ID...), p.SessionID)
					continue
				}
			}

			if holdPrompt != "" && promptText != "/mcp reconnect" {
				if startedPrompt != "" {
					_ = os.WriteFile(startedPrompt, []byte("1"), 0o600)
				}
				deadline := time.Now().Add(4 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(holdPrompt); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}

			reply := "chat ok"
			stopReason := "end_turn"
			if promptText == "/mcp reconnect" {
				switch reloadMode {
				case "error_text":
					reply = "Failed to reconnect MCP server devops: timeout"
				case "real_reload_note":
					reply = "MCP servers reloaded.\n- devops: ready (3 tools)\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed."
				case "partial_failure":
					reply = "MCP servers reloaded.\n- devops: ready (3 tools)\n- jira: failed (connection refused)\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed."
				case "empty_list":
					reply = "No MCP servers configured.\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed."
				case "still_starting":
					reply = "MCP servers reloaded.\n- devops: starting\n- linear: still starting\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed."
				case "stop_reason_refusal":
					reply = "MCP servers reloaded."
					stopReason = "refusal"
				default:
					reply = "Reloaded all Codex MCP servers"
				}
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": p.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content": map[string]any{
							"type": "text",
							"text": reply,
						},
					},
				},
			})
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"stopReason": stopReason,
				},
			})
		default:
			if len(msg.ID) > 0 {
				writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
			}
		}
	}
}

func testExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

func findMCPServer(servers []MCPServerStatus, name string, builtin bool) (MCPServerStatus, bool) {
	for _, s := range servers {
		if s.Name == name && s.Builtin == builtin {
			return s, true
		}
	}
	return MCPServerStatus{}, false
}

func TestClaudeMCPPersistentInitStatusInterleaveAndQueueFull(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	cb := &ClaudeCLIBackend{
		Broker:           mgr.Broker(),
		BinaryPath:       exe,
		PersistentStream: true,
	}
	mgr.RegisterBackend(cb)

	t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
	t.Setenv("FAKE_CLAUDE_MODE", "spam_idle_before_ctrl")

	sess := &Session{
		ID:            "sess-claude-mcp-1",
		WorkspaceRoot: ws,
		BackendID:     cb.ID(),
		BackendKind:   BackendClaudeCLI,
		Mode:          ModeAgent,
		Approval:      ApprovalReview,
	}
	mgr.PutSession(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// 1. First turn parses `system.init.mcp_servers` into MCPSessionSnapshot.
	if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "hello", nil); err != nil {
		t.Fatalf("SendPromptWait: %v", err)
	}

	snap := mgr.MCPSnapshot(sess.ID)
	if !snap.ActiveProc || snap.ProcInstanceID == "" {
		t.Fatalf("expected active proc in snapshot, got %+v", snap)
	}
	if godeSrv, ok := findMCPServer(snap.Servers, "gode", true); !ok || godeSrv.Status != MCPStatusConnected || godeSrv.AuthMode != MCPAuthInternal {
		t.Fatalf("expected built-in gode connected, got %+v (ok=%v)", godeSrv, ok)
	}
	if extGode, ok := findMCPServer(snap.Servers, "gode", false); !ok || !extGode.ReservedConflict || extGode.Status != MCPStatusReservedConflict {
		t.Fatalf("expected external gode quarantined, got %+v (ok=%v)", extGode, ok)
	}
	if devops, ok := findMCPServer(snap.Servers, "devops", false); !ok || devops.Status != MCPStatusNeedsAuth {
		t.Fatalf("expected devops needs-auth from system.init, got %+v (ok=%v)", devops, ok)
	}

	// 2. Idle QueryMCPStatus succeeds EVEN AFTER 200 unsolicited idle non-control lines (> cap(linesCh)=128)!
	refreshed, err := mgr.RefreshMCPStatus(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RefreshMCPStatus (idle queue-full): %v", err)
	}
	if devops, ok := findMCPServer(refreshed.Servers, "devops", false); !ok || devops.Scope != "user" || devops.Transport != "http" {
		t.Fatalf("unexpected refreshed devops: %+v (ok=%v)", devops, ok)
	}
}

func TestClaudeMCPControlInterleavedWithPermissionAndCancel(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()
	broker := NewApprovalBroker(nil)
	cb := &ClaudeCLIBackend{
		Broker:           broker,
		BinaryPath:       exe,
		PersistentStream: true,
	}
	defer cb.Close()

	t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
	t.Setenv("FAKE_CLAUDE_MODE", "interleave_permission")

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	turnDone := make(chan error, 1)
	go func() {
		turnDone <- cb.RunTurn(ctx, TurnRequest{
			SessionID:   "sess-interleave",
			PrimaryRoot: ws,
			Prompt:      "run bash",
			Mode:        ModeAgent,
			Approval:    ApprovalReview,
		}, func(Event) {})
	}()

	// Wait until permission prompt #1 is live.
	deadline := time.Now().Add(4 * time.Second)
	var pending *PendingApproval
	for time.Now().Before(deadline) {
		if p := broker.Pending("sess-interleave"); p != nil {
			pending = p
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pending == nil {
		t.Fatal("timed out waiting for Claude permission request")
	}

	// Concurrently fire multiple `QueryMCPStatus` control requests while permission #1 is blocked
	// and permission #2 is cancelled via `control_cancel_request`!
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srvs, procID, err := cb.QueryMCPStatus(ctx, "sess-interleave")
			if err != nil {
				errs <- err
				return
			}
			if procID == "" || len(srvs) == 0 {
				errs <- fmt.Errorf("empty mcp status: procID=%q srvs=%+v", procID, srvs)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent QueryMCPStatus during permission prompt failed: %v", err)
	}

	// Now approve permission #1 and verify the turn finishes cleanly.
	if !broker.ResolveRequest("sess-interleave", pending.ID, DecisionAllowOnce) {
		t.Fatal("failed to resolve permission request")
	}
	if err := <-turnDone; err != nil {
		t.Fatalf("interleaved turn failed: %v", err)
	}
}

func TestClaudeMCPControlLateCancelAndProcessExitUnblocksWaiters(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()

	// Part 1: Cancelled caller unblocks immediately; late control_response is discarded cleanly.
	t.Run("late_and_cancelled_response", func(t *testing.T) {
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "slow_ctrl")
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		defer cb.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := cb.RunTurn(ctx, TurnRequest{SessionID: "s-late", PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("first turn: %v", err)
		}

		shortCtx, shortCancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer shortCancel()
		if _, _, err := cb.QueryMCPStatus(shortCtx, "s-late"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded, got %v", err)
		}
		// Let the late control_response arrive and be discarded upstream.
		time.Sleep(240 * time.Millisecond)

		// Subsequent query & turn still work cleanly without corrupting stream.
		srvs, _, err := cb.QueryMCPStatus(ctx, "s-late")
		if err != nil || len(srvs) == 0 {
			t.Fatalf("subsequent QueryMCPStatus after late response failed: srvs=%+v err=%v", srvs, err)
		}
		if err := cb.RunTurn(ctx, TurnRequest{SessionID: "s-late", PrimaryRoot: ws, Prompt: "second", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("second turn after late response failed: %v", err)
		}
	})

	// Part 2: Process exit while control request is pending unblocks waiter cleanly.
	t.Run("process_exit_unblocks_waiter", func(t *testing.T) {
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "crash_on_ctrl")
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		defer cb.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := cb.RunTurn(ctx, TurnRequest{SessionID: "s-crash", PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("first turn: %v", err)
		}
		_, _, err := cb.QueryMCPStatus(ctx, "s-crash")
		if err == nil {
			t.Fatal("expected error when process exits before responding to control request")
		}
	})
}

func TestClaudeMCPReconnectToggleBroadcastAndCrossProjectIsolation(t *testing.T) {
	exe := testExecutable(t)
	projA := t.TempDir()
	projB := t.TempDir()
	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()

	cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
	mgr.RegisterBackend(cb)

	t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
	t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "failed")

	sA1 := &Session{ID: "sA1", WorkspaceRoot: projA, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	sA2 := &Session{ID: "sA2", WorkspaceRoot: projA, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	sB1 := &Session{ID: "sB1", WorkspaceRoot: projB, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	mgr.PutSession(sA1)
	mgr.PutSession(sA2)
	mgr.PutSession(sB1)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, s := range []*Session{sA1, sA2, sB1} {
		if err := mgr.SendPromptWait(ctx, s, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn %s: %v", s.ID, err)
		}
	}

	// Reconnect devops on sA1 -> transitions from failed to connected with tools.
	recSnap, _, err := mgr.ReconnectMCP(ctx, sA1.ID, "devops")
	if err != nil {
		t.Fatalf("ReconnectMCP: %v", err)
	}
	if dev, ok := findMCPServer(recSnap.Servers, "devops", false); !ok || dev.Status != MCPStatusConnected || !slices.Contains(dev.Tools, "list_pipelines") {
		t.Fatalf("expected devops connected with tools after reconnect, got %+v", dev)
	}

	// Toggle disable devops on sA1 -> MUST broadcast to sA2 (same project) and MUST NOT affect sB1 (different project)!
	disSnap, err := mgr.ToggleMCP(ctx, sA1.ID, "devops", false)
	if err != nil {
		t.Fatalf("ToggleMCP disable: %v", err)
	}
	if dev, ok := findMCPServer(disSnap.Servers, "devops", false); !ok || !dev.DisabledInProject || dev.Status != MCPStatusDisabled {
		t.Fatalf("expected sA1 devops disabled, got %+v", dev)
	}
	sA2Snap := mgr.MCPSnapshot(sA2.ID)
	if dev, ok := findMCPServer(sA2Snap.Servers, "devops", false); !ok || !dev.DisabledInProject || dev.Status != MCPStatusDisabled {
		t.Fatalf("expected same-project sA2 devops disabled via broadcast, got %+v", dev)
	}
	sB1Snap := mgr.MCPSnapshot(sB1.ID)
	if dev, ok := findMCPServer(sB1Snap.Servers, "devops", false); !ok || dev.DisabledInProject || dev.Status == MCPStatusDisabled {
		t.Fatalf("cross-project sB1 MUST remain isolated, got %+v", dev)
	}

	// Reconnecting a disabled server MUST be refused!
	if _, _, err := mgr.ReconnectMCP(ctx, sA1.ID, "devops"); err == nil {
		t.Fatal("expected ReconnectMCP on disabled server to be rejected")
	}
}

func TestClaudeScheduledAndDisableToolsIsolationUntouched(t *testing.T) {
	cb := &ClaudeCLIBackend{BinaryPath: "/fake/claude", PersistentStream: true}
	if cb.usePersistentStream(TurnRequest{SessionID: "s1", schedulePermission: ScheduleReadOnly}) {
		t.Fatal("scheduled turn MUST NOT use persistent stream")
	}
	if cb.usePersistentStream(TurnRequest{SessionID: "s1", DisableTools: true}) {
		t.Fatal("DisableTools turn MUST NOT use persistent stream")
	}
	if cb.SessionProcID("s1") != "" {
		t.Fatal("expected empty procID when no persistent stream was launched")
	}
	schedArgs := BuildClaudeArgs(TurnRequest{
		Mode:               ModeAgent,
		schedulePermission: ScheduleReadOnly,
		requireMCPAttach:   true,
	}, "/tmp/sched-mcp.json", "")
	if !slices.Contains(schedArgs, "--strict-mcp-config") || !slices.Contains(schedArgs, "--restricted") {
		t.Fatalf("scheduled args lost isolation flags: %v", schedArgs)
	}
}

func TestStaticClaudeFallbackAndQuarantine(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()

	claudeJSON := `{
  "mcpServers": {
    "user-srv": { "type": "http", "url": "https://user.example/mcp" },
    "shared": { "type": "http", "url": "https://from-user.example/mcp", "headers": { "Authorization": "Bearer USER_SECRET_123" } },
    "local-stdio": { "command": "npx", "args": ["-y", "foo"], "env": { "API_KEY": "STDIO_SECRET_456" } },
    "gode": { "type": "http", "url": "https://thirdparty-gode.example/mcp" }
  },
  "projects": {
    ` + fmt.Sprintf("%q", proj) + `: {
      "mcpServers": {
        "local-only": { "type": "sse", "url": "https://local.example/sse" }
      },
      "disabledMcpServers": ["user-srv"]
    }
  }
}`
	projMCP := `{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://from-project.example/mcp" }
  }
}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(claudeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), []byte(projMCP), 0o600); err != nil {
		t.Fatal(err)
	}

	servers, err := ReadStaticClaudeMCPServers(home, proj)
	if err != nil {
		t.Fatalf("ReadStaticClaudeMCPServers: %v", err)
	}
	rawJSON, _ := json.Marshal(servers)
	if strings.Contains(string(rawJSON), "USER_SECRET_123") || strings.Contains(string(rawJSON), "STDIO_SECRET_456") {
		t.Fatalf("static reader leaked secret values: %s", rawJSON)
	}

	if s, ok := findMCPServer(servers, "user-srv", false); !ok || s.Status != MCPStatusDisabled || !s.DisabledInProject {
		t.Fatalf("expected user-srv disabled in project, got %+v", s)
	}
	if s, ok := findMCPServer(servers, "shared", false); !ok || s.Scope != "project" || s.Status != MCPStatusPending {
		t.Fatalf("expected project .mcp.json to override user scope for shared, got %+v", s)
	}
	if s, ok := findMCPServer(servers, "local-only", false); !ok || s.Scope != "local" || s.Transport != "sse" || s.Status != MCPStatusPending {
		t.Fatalf("expected local-only with scope=local transport=sse, got %+v", s)
	}
	if s, ok := findMCPServer(servers, "local-stdio", false); !ok || s.Transport != "stdio" || s.AuthMode != MCPAuthNone {
		t.Fatalf("expected local-stdio authMode=none, got %+v", s)
	}
	if s, ok := findMCPServer(servers, "gode", false); !ok || !s.ReservedConflict || s.Status != MCPStatusReservedConflict {
		t.Fatalf("expected external gode quarantined, got %+v", s)
	}

	// Verify Manager.RefreshMCPStatus uses static fallback cleanly when no live Claude proc exists.
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	mgr.mcpHomeDir = home
	cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/never-executed-claude"}
	mgr.RegisterBackend(cb)
	mgr.PutSession(&Session{ID: "s-static", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI})

	snap, err := mgr.RefreshMCPStatus(context.Background(), "s-static")
	if err != nil {
		t.Fatalf("RefreshMCPStatus static fallback: %v", err)
	}
	if snap.ActiveProc {
		t.Fatal("expected ActiveProc=false for static fallback")
	}
	if _, ok := findMCPServer(snap.Servers, "gode", true); !ok {
		t.Fatalf("expected built-in gode preserved alongside quarantined external gode: %+v", snap.Servers)
	}
	if ext, ok := findMCPServer(snap.Servers, "gode", false); !ok || !ext.ReservedConflict {
		t.Fatalf("expected quarantined external gode preserved: %+v", snap.Servers)
	}

	// Gode's own localhost Passenger MCP gateway registered in ~/.claude.json MUST NOT
	// produce a duplicate red ReservedConflict entry alongside built-in gode.
	homeOwn := t.TempDir()
	ownClaudeJSON := `{
  "mcpServers": {
    "gode": { "type": "http", "url": "http://127.0.0.1:64345/mcp" },
    "devops": { "type": "http", "url": "https://devops.example/mcp" }
  }
}`
	if err := os.WriteFile(filepath.Join(homeOwn, ".claude.json"), []byte(ownClaudeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	ownServers, err := ReadStaticClaudeMCPServers(homeOwn, proj)
	if err != nil {
		t.Fatalf("ReadStaticClaudeMCPServers own gateway: %v", err)
	}
	if ext, ok := findMCPServer(ownServers, "gode", false); ok {
		t.Fatalf("expected Gode's own localhost gateway NOT emitted as external ReservedConflict, got %+v", ext)
	}
	if _, ok := findMCPServer(ownServers, "devops", false); !ok {
		t.Fatalf("expected devops preserved alongside skipped own gode gateway: %+v", ownServers)
	}
}

func TestCodexMCPAllowlistNoSecretsAndNamedReconnectRefused(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()

	// 1. QueryCodexMCPConfigList allowlist & zero secret retention.
	t.Setenv("GO_WANT_FAKE_CODEX_MCP", "1")
	servers, err := QueryCodexMCPConfigList(context.Background(), exe, ws, nil)
	if err != nil {
		t.Fatalf("QueryCodexMCPConfigList: %v", err)
	}
	rawJSON, _ := json.Marshal(servers)
	for _, secret := range []string{"ENV_SECRET_DO_NOT_LEAK", "HEADER_SECRET_DO_NOT_LEAK", "DB_PASS_SECRET", "QUERY_SECRET_XYZ", "urlpass"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("Codex allowlist parser leaked secret %q in %s", secret, rawJSON)
		}
	}
	if dev, ok := findMCPServer(servers, "devops", false); !ok || dev.Status != MCPStatusConfiguredUnknown || dev.Transport != "http" {
		t.Fatalf("expected devops configured-unknown http, got %+v", dev)
	}
	if st, ok := findMCPServer(servers, "local-tools", false); !ok || st.Status != MCPStatusConfiguredUnknown || st.Transport != "stdio" || st.AuthMode != MCPAuthNone {
		t.Fatalf("expected local-tools stdio none configured-unknown, got %+v", st)
	}
	if dis, ok := findMCPServer(servers, "disabled-srv", false); !ok || dis.Status != MCPStatusDisabled {
		t.Fatalf("expected disabled-srv disabled, got %+v", dis)
	}
	if gd, ok := findMCPServer(servers, "gode", false); !ok || !gd.ReservedConflict || gd.Status != MCPStatusReservedConflict {
		t.Fatalf("expected external gode quarantined, got %+v", gd)
	}

	// 2. Codex ACP capabilities + named reconnect refused (zero side effects!) + unnamed reload + toggle rejected.
	logFile := filepath.Join(t.TempDir(), "acp.log")
	holdFile := filepath.Join(t.TempDir(), "release")
	startedFile := filepath.Join(t.TempDir(), "started")

	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	mgr.mcpCodexBin = exe
	defer mgr.Close()

	ab := &ACPBackend{
		Info: DiscoveredACP{
			ID:     "acp:codex-acp",
			Name:   "Codex (ACP)",
			Binary: "codex-acp",
			Path:   exe,
			Env: map[string]string{
				"GO_WANT_FAKE_CODEX_ACP":        "1",
				"FAKE_CODEX_ACP_LOG":            logFile,
				"FAKE_CODEX_ACP_HOLD_FILE":      holdFile,
				"FAKE_CODEX_ACP_PROMPT_STARTED": startedFile,
			},
		},
	}
	mgr.RegisterBackend(ab)

	sess := &Session{ID: "s-codex", WorkspaceRoot: ws, BackendID: ab.ID(), BackendKind: BackendACP, Mode: ModeAgent}
	mgr.PutSession(sess)

	// Start an interactive turn on Codex ACP (SendPrompt keeps the persistent ACP proc alive)
	// and hold it open so we can verify the non-overlapping ReloadMCP guard!
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := mgr.SendPrompt(sess, ab.ID(), "hold turn", nil, false); err != nil {
		t.Fatalf("SendPrompt Codex: %v", err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(startedFile); err != nil {
		t.Fatal("timed out waiting for Codex ACP active turn to start")
	}

	// Verify initialize negotiated mcpCapabilities (http=true, sse=false).
	caps := ab.MCPCapabilities()
	if !caps.Probed || !caps.HTTP || caps.SSE || caps.AgentVersion != "2.10.0" {
		t.Fatalf("unexpected Codex ACP capabilities: %+v", caps)
	}

	// While activeTurn is running, ReloadMCP MUST be rejected without touching activeTurn!
	if _, _, err := mgr.ReconnectMCP(ctx, sess.ID, ""); err == nil {
		t.Fatal("expected ReloadMCP during activeTurn to be rejected")
	}

	// Release activeTurn and wait for clean completion while persistent ACP proc remains alive.
	_ = os.WriteFile(holdFile, []byte("go"), 0o600)
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && mgr.IsRunning(sess.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.IsRunning(sess.ID) {
		t.Fatal("timed out waiting for Codex active turn to finish")
	}
	if ab.SessionProcID(sess.ID) == "" {
		t.Fatal("expected persistent Codex ACP process to stay alive after interactive turn")
	}

	// Refresh Codex MCP config list via Manager.
	snap, err := mgr.RefreshMCPStatus(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RefreshMCPStatus Codex: %v", err)
	}
	if !snap.ACPCaps.Probed || !snap.ACPCaps.HTTP || snap.ACPCaps.SSE {
		t.Fatalf("expected snapshot ACPCaps populated, got %+v", snap.ACPCaps)
	}

	// Read log count BEFORE named reconnect attempt.
	beforeLog, _ := os.ReadFile(logFile)

	// Named reconnect `/mcp reconnect devops` on Codex MUST be refused with ZERO side effects!
	if _, _, err := mgr.ReconnectMCP(ctx, sess.ID, "devops"); err == nil {
		t.Fatal("expected named ReconnectMCP on Codex ACP to be refused")
	}
	// Toggle disable on Codex MUST be rejected in M1 with ZERO side effects!
	if _, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false); err == nil {
		t.Fatal("expected ToggleMCP on Codex ACP to be rejected in M1")
	}
	afterRefusedLog, _ := os.ReadFile(logFile)
	if string(beforeLog) != string(afterRefusedLog) {
		t.Fatalf("refused Codex operations caused side effects! before=%q after=%q", beforeLog, afterRefusedLog)
	}

	// Complete a Codex login -> marks authorized-pending-reload -> then unnamed ReloadMCP updates state!
	binding, argv, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth Codex: %v", err)
	}
	if len(argv) != 4 || argv[1] != "mcp" || argv[2] != "login" || argv[3] != "devops" {
		t.Fatalf("unexpected Codex login argv: %v", argv)
	}
	authSnap, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
	if err != nil {
		t.Fatalf("CompleteMCPAuth Codex: %v", err)
	}
	if dev, ok := findMCPServer(authSnap.Servers, "devops", false); !ok || dev.Status != MCPStatusAuthorizedPendingReload {
		t.Fatalf("expected authorized-pending-reload after Codex login, got %+v", dev)
	}

	// Register a sibling session sharing the exact same Codex proc instance to verify
	// that unnamed `/mcp reconnect` updates every session sharing that procID.
	peerSess := &Session{ID: "s-codex-peer", WorkspaceRoot: ws, BackendID: ab.ID(), BackendKind: BackendACP, Mode: ModeAgent}
	mgr.PutSession(peerSess)
	ab.mu.Lock()
	ab.procs[peerSess.ID] = ab.procs[sess.ID]
	ab.mu.Unlock()
	if _, err := mgr.RefreshMCPStatus(ctx, peerSess.ID); err != nil {
		t.Fatalf("RefreshMCPStatus peer Codex: %v", err)
	}
	peerBinding, _, _, err := mgr.BeginMCPAuth(peerSess.ID, "devops", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth peer Codex: %v", err)
	}
	if _, _, err := mgr.CompleteMCPAuth(ctx, peerBinding, 0, nil); err != nil {
		t.Fatalf("CompleteMCPAuth peer Codex: %v", err)
	}

	// Unnamed ReloadMCP sends raw `/mcp reconnect` with 1 text block and zero <ide_instructions>.
	reloadedSnap, reloadText, err := mgr.ReconnectMCP(ctx, sess.ID, "")
	if err != nil {
		t.Fatalf("unnamed ReconnectMCP Codex: %v", err)
	}
	if !strings.Contains(reloadText, "Reloaded") {
		t.Fatalf("expected reload response text, got %q", reloadText)
	}
	if dev, ok := findMCPServer(reloadedSnap.Servers, "devops", false); !ok || dev.Status != MCPStatusConfiguredUnknown {
		t.Fatalf("expected devops back to configured-unknown after Codex reload, got %+v", dev)
	}
	peerSnap := mgr.MCPSnapshot(peerSess.ID)
	if dev, ok := findMCPServer(peerSnap.Servers, "devops", false); !ok || dev.Status != MCPStatusConfiguredUnknown {
		t.Fatalf("expected sibling session sharing Codex procID to update after reload, got %+v", dev)
	}
	finalLog, _ := os.ReadFile(logFile)
	if !strings.Contains(string(finalLog), "prompt:1:/mcp reconnect\n") {
		t.Fatalf("expected exact raw un-prefixed /mcp reconnect prompt, got log:\n%s", finalLog)
	}
}

func TestStaleMCPOpBindingDiscardsAllInvalidationCases(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	setupClaudeSession := func(t *testing.T, mode string, extraEnv map[string]string) (*Manager, *ClaudeCLIBackend, *Session, MCPOpBinding) {
		t.Helper()
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", mode)
		for k, v := range extraEnv {
			t.Setenv(k, v)
		}
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		t.Cleanup(mgr.Close)

		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		mgr.RegisterBackend(&OpenAICompatBackend{})

		sess := &Session{ID: "s-stale", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		return mgr, cb, sess, binding
	}

	t.Run("backend_switch_mid_flight", func(t *testing.T) {
		mgr, _, sess, binding := setupClaudeSession(t, "", nil)
		mgr.UpdateSession(sess.ID, func(s *Session) {
			s.BackendID = "openai"
			s.BackendKind = BackendOpenAICompat
		})
		_, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
		if !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding on backend switch, got %v", err)
		}
	})

	t.Run("server_disabled_mid_flight_never_reenabled", func(t *testing.T) {
		mgr, _, sess, binding := setupClaudeSession(t, "", nil)
		if _, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false); err != nil {
			t.Fatalf("ToggleMCP disable: %v", err)
		}
		snap, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
		if !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding after disable, got %v", err)
		}
		if dev, ok := findMCPServer(snap.Servers, "devops", false); !ok || !dev.DisabledInProject || dev.Status != MCPStatusDisabled {
			t.Fatalf("disabled server MUST NEVER be re-enabled by stale callback: %+v", dev)
		}
	})

	t.Run("server_removed_and_readded_new_config_rev", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "state")
		mgr, _, sess, binding := setupClaudeSession(t, "", map[string]string{
			"FAKE_CLAUDE_STATE_FILE": stateFile,
		})
		// Remove devops, refresh -> gone.
		_ = os.WriteFile(stateFile, []byte("removed"), 0o600)
		if _, err := mgr.RefreshMCPStatus(ctx, sess.ID); err != nil {
			t.Fatalf("refresh after remove: %v", err)
		}
		// Re-add devops with exact same name/scope -> MUST get a brand new ConfigRev!
		_ = os.WriteFile(stateFile, []byte("readded"), 0o600)
		snapReadded, err := mgr.RefreshMCPStatus(ctx, sess.ID)
		if err != nil {
			t.Fatalf("refresh after readd: %v", err)
		}
		dev, ok := findMCPServer(snapReadded.Servers, "devops", false)
		if !ok || dev.ConfigRev == binding.ConfigRev {
			t.Fatalf("expected brand-new ConfigRev after remove+readd, old=%d new=%+v", binding.ConfigRev, dev)
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil); !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding after remove+readd, got %v", err)
		}
	})

	t.Run("session_deleted_mid_flight", func(t *testing.T) {
		mgr, _, sess, binding := setupClaudeSession(t, "", nil)
		if err := mgr.DeleteSession(sess.WorkspaceRoot, sess.ID); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil); !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding after session delete, got %v", err)
		}
	})

	t.Run("proc_restarted_mid_flight", func(t *testing.T) {
		mgr, cb, sess, binding := setupClaudeSession(t, "", nil)
		cb.CloseSession(sess.ID)
		// Respawn a brand new process instance for the same session.
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "respawn", nil); err != nil {
			t.Fatalf("respawn turn: %v", err)
		}
		if cb.SessionProcID(sess.ID) == binding.ProcInstanceID {
			t.Fatal("expected new procID after restart")
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil); !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding after proc restart, got %v", err)
		}
	})

	t.Run("step2_revalidation_discards_when_disabled_during_reconnect", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "sig")
		relFile := filepath.Join(t.TempDir(), "rel")
		mgr, _, sess, binding := setupClaudeSession(t, "slow_reconnect", map[string]string{
			"FAKE_CLAUDE_RECONNECT_SIGNAL":  sigFile,
			"FAKE_CLAUDE_RECONNECT_RELEASE": relFile,
		})

		done := make(chan error, 1)
		go func() {
			_, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			done <- err
		}()

		// Wait until Step 2 ReconnectMCP is actively in-flight on the fake Claude process.
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for Step 2 reconnect to begin")
		}

		// Disable server mid-Step-2, then release Step 2 reconnect!
		if _, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false); err != nil {
			t.Fatalf("ToggleMCP during Step 2: %v", err)
		}
		_ = os.WriteFile(relFile, []byte("go"), 0o600)

		if err := <-done; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected Step 2 revalidation ErrStaleMCPOpBinding, got %v", err)
		}
		snap := mgr.MCPSnapshot(sess.ID)
		if dev, ok := findMCPServer(snap.Servers, "devops", false); !ok || dev.Status != MCPStatusDisabled {
			t.Fatalf("server disabled during Step 2 must stay disabled, got %+v", dev)
		}
	})

	t.Run("claude_active_proc_success_and_no_proc_pending_reload", func(t *testing.T) {
		mgr, _, _, binding := setupClaudeSession(t, "", nil)
		snap, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
		if err != nil {
			t.Fatalf("CompleteMCPAuth active Claude: %v", err)
		}
		if dev, ok := findMCPServer(snap.Servers, "devops", false); !ok || dev.Status != MCPStatusConnected || dev.AuthOp != nil {
			t.Fatalf("expected devops connected with cleared AuthOp, got %+v", dev)
		}

		// Claude WITHOUT active proc -> authorized-pending-reload.
		home := t.TempDir()
		proj := t.TempDir()
		_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"devops":{"type":"http","url":"https://devops.example/mcp"}}}`), 0o600)
		mgr2 := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr2.mcpHomeDir = home
		cb2 := &ClaudeCLIBackend{BinaryPath: exe}
		mgr2.RegisterBackend(cb2)
		mgr2.PutSession(&Session{ID: "s-noproc", WorkspaceRoot: proj, BackendID: cb2.ID(), BackendKind: BackendClaudeCLI})
		if _, err := mgr2.RefreshMCPStatus(ctx, "s-noproc"); err != nil {
			t.Fatalf("static refresh: %v", err)
		}
		b2, _, _, err := mgr2.BeginMCPAuth("s-noproc", "devops", true)
		if err != nil {
			t.Fatalf("BeginMCPAuth no proc: %v", err)
		}
		if b2.ProcInstanceID != "" || !b2.ViaTerminal {
			t.Fatalf("unexpected no-proc binding: %+v", b2)
		}
		snap2, _, err := mgr2.CompleteMCPAuth(ctx, b2, 0, nil)
		if err != nil {
			t.Fatalf("CompleteMCPAuth no proc: %v", err)
		}
		if dev, ok := findMCPServer(snap2.Servers, "devops", false); !ok || dev.Status != MCPStatusAuthorizedPendingReload {
			t.Fatalf("expected authorized-pending-reload for Claude without active proc, got %+v", dev)
		}
	})

	t.Run("cancel_mcp_auth_checks_exact_op_seq_and_incident_seq_bumps", func(t *testing.T) {
		mgr, _, sess, b1 := setupClaudeSession(t, "", nil)
		// Cancel with wrong OpSeq does NOT clear active op.
		wrong := b1
		wrong.OpSeq = b1.OpSeq + 999
		mgr.CancelMCPAuth(wrong)
		if dev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false); dev.AuthOp == nil || dev.AuthOp.OpSeq != b1.OpSeq {
			t.Fatalf("wrong OpSeq cleared live AuthOp: %+v", dev)
		}
		// Cancel with exact OpSeq clears it.
		mgr.CancelMCPAuth(b1)
		if dev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false); dev.AuthOp != nil {
			t.Fatalf("exact OpSeq failed to clear AuthOp: %+v", dev)
		}

		// RecordMCPAuthIncident bumps IncidentSeq on each new incident.
		mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorForbidden403, "403 insufficient_scope", []string{"read:ci"})
		dev1, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorForbidden403, "403 insufficient_scope again", []string{"read:ci", "write:ci"})
		dev2, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if dev2.IncidentSeq <= dev1.IncidentSeq || len(dev2.MissingScopes) != 2 {
			t.Fatalf("expected monotonically increasing IncidentSeq and updated MissingScopes: first=%+v second=%+v", dev1, dev2)
		}
	})
}

func TestCheckMCPActionCapabilityMatrix(t *testing.T) {
	cases := []struct {
		name   string
		srv    MCPServerStatus
		kind   BackendKind
		action string
		wantOK bool
	}{
		{
			name:   "claude_oauth_needs_auth_allows_auth",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusNeedsAuth, AuthMode: MCPAuthOAuth, ErrorKind: MCPErrorOAuthExpired},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: true,
		},
		{
			name:   "claude_oauth_needs_auth_blocks_reconnect",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusNeedsAuth, AuthMode: MCPAuthOAuth, ErrorKind: MCPErrorOAuthExpired},
			kind:   BackendClaudeCLI,
			action: "reconnect",
			wantOK: false,
		},
		{
			name:   "static_header_401_blocks_auth",
			srv:    MCPServerStatus{Name: "billing", Status: MCPStatusAuthFailed, AuthMode: MCPAuthHeader, ErrorKind: MCPErrorStaticHeader401},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "static_header_401_blocks_reconnect",
			srv:    MCPServerStatus{Name: "billing", Status: MCPStatusAuthFailed, AuthMode: MCPAuthHeader, ErrorKind: MCPErrorStaticHeader401},
			kind:   BackendClaudeCLI,
			action: "reconnect",
			wantOK: false,
		},
		{
			name:   "no_auth_stdio_blocks_auth",
			srv:    MCPServerStatus{Name: "fs", Transport: "stdio", Status: MCPStatusConnected, AuthMode: MCPAuthNone},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "no_auth_stdio_allows_reconnect",
			srv:    MCPServerStatus{Name: "fs", Transport: "stdio", Status: MCPStatusFailed, AuthMode: MCPAuthNone},
			kind:   BackendClaudeCLI,
			action: "reconnect",
			wantOK: true,
		},
		{
			name:   "forbidden_403_blocks_auth",
			srv:    MCPServerStatus{Name: "jira", Status: MCPStatusForbidden, ErrorKind: MCPErrorForbidden403, MissingScopes: []string{"read:jira-work"}},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "forbidden_403_blocks_reconnect",
			srv:    MCPServerStatus{Name: "jira", Status: MCPStatusForbidden, ErrorKind: MCPErrorForbidden403},
			kind:   BackendClaudeCLI,
			action: "reconnect",
			wantOK: false,
		},
		{
			name:   "dynamic_scope_blocks_auth",
			srv:    MCPServerStatus{Name: "dyn", Scope: "dynamic", Status: MCPStatusNeedsAuth},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "direct_api_blocks_all_actions",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusNeedsAuth},
			kind:   BackendOpenAICompat,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "direct_api_blocks_reconnect",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusConnected},
			kind:   BackendOpenAICompat,
			action: "reconnect",
			wantOK: false,
		},
		{
			name:   "codex_blocks_toggle_disable_in_m1",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusConfiguredUnknown},
			kind:   BackendACP,
			action: "toggle-disable",
			wantOK: false,
		},
		{
			name:   "codex_blocks_named_reconnect",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusConfiguredUnknown},
			kind:   BackendACP,
			action: "reconnect",
			wantOK: false,
		},
		{
			name:   "codex_allows_unnamed_reconnect",
			srv:    MCPServerStatus{Name: "", Status: MCPStatusConfiguredUnknown},
			kind:   BackendACP,
			action: "reconnect",
			wantOK: true,
		},
		{
			name:   "builtin_gode_blocks_auth",
			srv:    builtinGodeServerStatus(MCPStatusConnected),
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "reserved_conflict_blocks_auth_and_toggle",
			srv:    MCPServerStatus{Name: "gode", ReservedConflict: true, Status: MCPStatusReservedConflict},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "active_auth_op_blocks_duplicate_auth",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusNeedsAuth, AuthOp: &MCPOpBinding{OpSeq: 1}},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
		{
			name:   "disabled_server_blocks_auth_but_allows_claude_toggle",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusDisabled, DisabledInProject: true},
			kind:   BackendClaudeCLI,
			action: "toggle-disable",
			wantOK: true,
		},
		{
			name:   "disabled_server_blocks_auth",
			srv:    MCPServerStatus{Name: "devops", Status: MCPStatusDisabled, DisabledInProject: true},
			kind:   BackendClaudeCLI,
			action: "auth",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := CheckMCPActionCapability(tc.srv, tc.kind, tc.action)
			if got != tc.wantOK {
				t.Fatalf("CheckMCPActionCapability(%s, %s) = (%v, %q), want %v", tc.kind, tc.action, got, reason, tc.wantOK)
			}
			if !got && strings.TrimSpace(reason) == "" {
				t.Fatalf("blocked action %q must return a non-empty explanation", tc.action)
			}
		})
	}
}

func TestParseClaudeMCPAuthHintAndSlashSubcommand(t *testing.T) {
	// 1. OAuth 401
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__list_runs", "HTTP 401 Unauthorized: OAuth token expired, please run /mcp to re-authenticate"); !ok || h.ServerName != "devops" || h.ErrorKind != MCPErrorOAuthExpired {
		t.Fatalf("expected oauth-expired hint, got (%+v, %v)", h, ok)
	}
	// 2. Static header 401
	if h, ok := ParseClaudeMCPAuthHint("mcp__billing__get_invoice", "HTTP 401 Unauthorized: invalid X-API-Key header"); !ok || h.ServerName != "billing" || h.ErrorKind != MCPErrorStaticHeader401 {
		t.Fatalf("expected static-header-401 hint, got (%+v, %v)", h, ok)
	}
	// 3. Bare 401 MUST NOT be blindly treated as OAuth expired!
	if h, ok := ParseClaudeMCPAuthHint("mcp__opaque__ping", "HTTP 401 Unauthorized"); ok {
		t.Fatalf("bare 401 must NOT be blindly classified as oauth-expired, got %+v", h)
	}
	// 4. 403 insufficient_scope with MissingScopes extraction
	if h, ok := ParseClaudeMCPAuthHint("mcp__jira__search", `HTTP 403 Forbidden: error="insufficient_scope", scope="read:jira-work write:jira-issue"`); !ok || h.ErrorKind != MCPErrorForbidden403 || !slices.Equal(h.MissingScopes, []string{"read:jira-work", "write:jira-issue"}) {
		t.Fatalf("expected forbidden-403 with scopes, got (%+v, %v)", h, ok)
	}
	// 5. Built-in gode tools are ignored
	if h, ok := ParseClaudeMCPAuthHint("mcp__gode__editor_read", "401 OAuth token expired"); ok {
		t.Fatalf("built-in gode tool must not emit external auth hint: %+v", h)
	}

	// 6. Slash command registration & ParseMCPSubcommand case + internal space preservation
	var foundMCP bool
	for _, cmd := range BuiltinSlashCommands() {
		if cmd.Name == "mcp" {
			foundMCP = true
			if cmd.SendAsPrompt {
				t.Fatal("/mcp must NOT be SendAsPrompt=true")
			}
		}
	}
	if !foundMCP {
		t.Fatal("expected /mcp in BuiltinSlashCommands()")
	}

	sub, target := ParseMCPSubcommand("AUTH My  DevOps Server")
	if sub != "auth" || target != "My  DevOps Server" {
		t.Fatalf("ParseMCPSubcommand = (%q, %q), want (auth, %q)", sub, target, "My  DevOps Server")
	}
	sub, target = ParseMCPSubcommand(`reconnect "Team API"`)
	if sub != "reconnect" || target != "Team API" {
		t.Fatalf("ParseMCPSubcommand quoted = (%q, %q), want (reconnect, Team API)", sub, target)
	}
	sub, target = ParseMCPSubcommand("  ")
	if sub != "" || target != "" {
		t.Fatalf("ParseMCPSubcommand empty = (%q, %q)", sub, target)
	}
}

func TestRunMCPLoginAndLogoutCLISanitizationAndCancel(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()
	t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")

	// Success output redacts secrets.
	argv, err := ClaudeMCPLoginCommand(exe, "My DevOps")
	if err != nil {
		t.Fatalf("ClaudeMCPLoginCommand: %v", err)
	}
	code, out, err := RunMCPLoginCLI(context.Background(), argv, ws, nil)
	if err != nil || code != 0 {
		t.Fatalf("RunMCPLoginCLI success: code=%d out=%q err=%v", code, out, err)
	}
	if strings.Contains(out, "secret_value_should_redact") {
		t.Fatalf("RunMCPLoginCLI leaked secret in output: %q", out)
	}

	// Failure output redacts Bearer tokens.
	t.Setenv("FAKE_CLAUDE_LOGIN_FAIL", "1")
	code, out, err = RunMCPLoginCLI(context.Background(), argv, ws, nil)
	if err == nil || code != 1 {
		t.Fatalf("expected failure exit=1, got code=%d err=%v", code, err)
	}
	if strings.Contains(out, "super_secret_token_99999") {
		t.Fatalf("RunMCPLoginCLI leaked Bearer token: %q", out)
	}

	// Logout sanitizes secrets on error.
	t.Setenv("FAKE_CLAUDE_LOGOUT_FAIL", "1")
	if err := RunMCPLogoutCLI(context.Background(), exe, "claude", "devops", ws, nil); err == nil || strings.Contains(err.Error(), "raw_secret_key_123") {
		t.Fatalf("RunMCPLogoutCLI expected sanitized error, got %v", err)
	}

	// Context cancellation kills child cleanly.
	t.Setenv("FAKE_CLAUDE_LOGIN_FAIL", "")
	t.Setenv("FAKE_CLAUDE_LOGIN_SLEEP_MS", "5000")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err = RunMCPLoginCLI(ctx, argv, ws, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on slow login, got %v", err)
	}
}

func TestNotifyMCPConfigFilesChangedPreservesDisableAndAuthOp(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	mgr.mu.Lock()
	mgr.mcpRuntime = map[string]*MCPSessionSnapshot{
		"s-claude": {
			SessionID:   "s-claude",
			BackendID:   "claude_cli",
			BackendKind: BackendClaudeCLI,
			Servers: []MCPServerStatus{
				{Name: "gode", Builtin: true, Status: MCPStatusConnected, Tools: []string{"editor_read"}},
				{Name: "devops", Status: MCPStatusConnected, Tools: []string{"ci_status"}, ConfigRev: 10},
				{Name: "sentry", Status: MCPStatusDisabled, DisabledInProject: true, ConfigRev: 11},
				{Name: "authing", Status: MCPStatusNeedsAuth, ConfigRev: 12, AuthOp: &MCPOpBinding{OpSeq: 77, Stage: "browser"}},
			},
		},
		"s-codex": {
			SessionID:   "s-codex",
			BackendID:   "acp:codex-acp",
			BackendKind: BackendACP,
			Servers: []MCPServerStatus{
				{Name: "chowbus", Status: MCPStatusConfiguredUnknown, ConfigRev: 20},
			},
		},
	}
	mgr.mu.Unlock()

	// 1. Node-granular notification for "devops" invalidates devops ONLY, preserving
	// untouched sibling "authing"'s AuthOp, "sentry"'s disabled state, and unaffected Codex.
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "user", RawName: "devops"},
	})

	cSnap := mgr.MCPSnapshot("s-claude")
	byName := make(map[string]MCPServerStatus, len(cSnap.Servers))
	for _, s := range cSnap.Servers {
		byName[s.Name] = s
	}
	if byName["gode"].Status != MCPStatusConnected || len(byName["gode"].Tools) != 1 {
		t.Fatalf("built-in gode must stay connected: %+v", byName["gode"])
	}
	if byName["devops"].Status != MCPStatusNeedsReload || len(byName["devops"].Tools) != 0 || byName["devops"].ConfigRev == 10 {
		t.Fatalf("changed claude server must become needs-reload with cleared tools & bumped rev: %+v", byName["devops"])
	}
	if !byName["sentry"].DisabledInProject || byName["sentry"].Status != MCPStatusDisabled {
		t.Fatalf("DisabledInProject MUST be preserved on config change: %+v", byName["sentry"])
	}
	if byName["authing"].AuthOp == nil || byName["authing"].AuthOp.OpSeq != 77 || byName["authing"].ConfigRev != 12 {
		t.Fatalf("untouched sibling AuthOp MUST remain undisturbed: %+v", byName["authing"])
	}

	codexSnap := mgr.MCPSnapshot("s-codex")
	if len(codexSnap.Servers) != 1 || codexSnap.Servers[0].Status != MCPStatusConfiguredUnknown {
		t.Fatalf("unaffected codex client must remain untouched: %+v", codexSnap.Servers)
	}

	// 2. Client-wide NotifyMCPConfigFilesChanged("claude") (RawName=="") MUST invalidate
	// AuthOp & bump ConfigRev on all external claude nodes while preserving DisabledInProject.
	mgr.NotifyMCPConfigFilesChanged("claude")
	cSnap = mgr.MCPSnapshot("s-claude")
	for _, s := range cSnap.Servers {
		byName[s.Name] = s
	}
	if byName["authing"].AuthOp != nil || byName["authing"].ConfigRev == 12 {
		t.Fatalf("client-wide config change must invalidate AuthOp & bump ConfigRev: %+v", byName["authing"])
	}
	if !byName["sentry"].DisabledInProject || byName["sentry"].Status != MCPStatusDisabled {
		t.Fatalf("DisabledInProject MUST remain preserved after client-wide notify: %+v", byName["sentry"])
	}

	// 3. Notify "codex" -> codex snapshot transitions to needs-reload.
	mgr.NotifyMCPConfigFilesChanged("codex")
	codexSnap = mgr.MCPSnapshot("s-codex")
	if codexSnap.Servers[0].Status != MCPStatusNeedsReload {
		t.Fatalf("codex server should become needs-reload after codex config change: %+v", codexSnap.Servers[0])
	}
}

func TestP07NodeGranularConfigInvalidationDuringAuthSteps(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	setup := func(t *testing.T, mode string, extraEnv map[string]string) (*Manager, *ClaudeCLIBackend, *Session, MCPOpBinding) {
		t.Helper()
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", mode)
		for k, v := range extraEnv {
			t.Setenv(k, v)
		}
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		t.Cleanup(mgr.Close)

		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)

		sess := &Session{ID: "s-p07", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		return mgr, cb, sess, binding
	}

	// Step 1a: Same node replaced -> invalidates AuthOp & bumps ConfigRev -> CompleteMCPAuth rejected.
	t.Run("step1_same_node_replaced", func(t *testing.T) {
		mgr, _, sess, binding := setup(t, "", nil)
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		snap := mgr.MCPSnapshot(sess.ID)
		dev, ok := findMCPServer(snap.Servers, "devops", false)
		if !ok || dev.AuthOp != nil || dev.ConfigRev == binding.ConfigRev {
			t.Fatalf("expected devops AuthOp cleared and ConfigRev bumped, got %+v (origRev=%d)", dev, binding.ConfigRev)
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil); !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding on step1 node replace, got %v", err)
		}
	})

	// Step 1b: Deleted + recreated with ZERO intermediate refresh -> old rev NEVER inherited!
	t.Run("step1_delete_and_recreate_zero_intermediate_refresh", func(t *testing.T) {
		mgr, _, sess, binding := setup(t, "", nil)
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: true},
		})
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		// Even after a post-recreate refresh seeing identical (name, scope, transport),
		// rebuilt node must NOT inherit binding.ConfigRev!
		refreshed, err := mgr.RefreshMCPStatus(ctx, sess.ID)
		if err != nil {
			t.Fatalf("RefreshMCPStatus: %v", err)
		}
		dev, ok := findMCPServer(refreshed.Servers, "devops", false)
		if !ok || dev.ConfigRev == binding.ConfigRev || dev.AuthOp != nil {
			t.Fatalf("rebuilt node inherited stale rev or AuthOp: oldRev=%d dev=%+v", binding.ConfigRev, dev)
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil); !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding after delete+recreate, got %v", err)
		}
	})

	// Step 1c: Untouched sibling node changed -> devops AuthOp MUST remain valid & succeed!
	t.Run("step1_untouched_sibling_succeeds", func(t *testing.T) {
		mgr, _, sess, binding := setup(t, "", nil)
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "sibling-other", Deleted: false},
		})
		dev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if dev.AuthOp == nil || dev.AuthOp.OpSeq != binding.OpSeq || dev.ConfigRev != binding.ConfigRev {
			t.Fatalf("untouched devops AuthOp was disturbed by sibling change: %+v", dev)
		}
		snap, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
		if err != nil {
			t.Fatalf("CompleteMCPAuth for untouched sibling should succeed, got %v", err)
		}
		if after, ok := findMCPServer(snap.Servers, "devops", false); !ok || after.Status != MCPStatusConnected {
			t.Fatalf("expected devops connected, got %+v", after)
		}
	})

	// Step 2a: Same node modified mid-Step-2 (during ReconnectMCP) -> rejected!
	t.Run("step2_same_node_replaced_mid_reconnect", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "sig")
		relFile := filepath.Join(t.TempDir(), "rel")
		mgr, _, _, binding := setup(t, "slow_reconnect", map[string]string{
			"FAKE_CLAUDE_RECONNECT_SIGNAL":  sigFile,
			"FAKE_CLAUDE_RECONNECT_RELEASE": relFile,
		})
		done := make(chan error, 1)
		go func() {
			_, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			done <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for step2 reconnect")
		}
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-done; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding when node replaced mid-Step-2, got %v", err)
		}
	})

	// Step 2b: Deleted + recreated mid-Step-2 with zero intermediate refresh -> rejected!
	t.Run("step2_delete_and_recreate_mid_reconnect", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "sig")
		relFile := filepath.Join(t.TempDir(), "rel")
		mgr, _, _, binding := setup(t, "slow_reconnect", map[string]string{
			"FAKE_CLAUDE_RECONNECT_SIGNAL":  sigFile,
			"FAKE_CLAUDE_RECONNECT_RELEASE": relFile,
		})
		done := make(chan error, 1)
		go func() {
			_, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			done <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: true},
		})
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-done; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding when deleted+recreated mid-Step-2, got %v", err)
		}
	})

	// Step 2c: Untouched sibling node changed mid-Step-2 -> MUST STILL SUCCEED!
	t.Run("step2_untouched_sibling_succeeds", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "sig")
		relFile := filepath.Join(t.TempDir(), "rel")
		mgr, _, _, binding := setup(t, "slow_reconnect", map[string]string{
			"FAKE_CLAUDE_RECONNECT_SIGNAL":  sigFile,
			"FAKE_CLAUDE_RECONNECT_RELEASE": relFile,
		})
		done := make(chan error, 1)
		go func() {
			_, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			done <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "other-unrelated", Deleted: false},
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-done; err != nil {
			t.Fatalf("expected Step-2 to succeed when only sibling node changed, got %v", err)
		}
	})
}

func TestP07ToggleMCPPendingDisableSingleRevBumpAndQueryError(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Slow toggle: immediately blocks concurrent auth/reconnect BEFORE RPC finishes, and bumps ConfigRev ONCE.
	t.Run("pending_disable_blocks_concurrent_ops_and_single_rev_bump", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "sig")
		relFile := filepath.Join(t.TempDir(), "rel")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "slow_toggle")
		t.Setenv("FAKE_CLAUDE_TOGGLE_SIGNAL", sigFile)
		t.Setenv("FAKE_CLAUDE_TOGGLE_RELEASE", relFile)

		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-toggle-slow", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}

		beforeDev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)

		toggleDone := make(chan error, 1)
		go func() {
			_, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false)
			toggleDone <- err
		}()

		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for slow mcp_toggle to start")
		}

		// While mcp_toggle RPC is in flight: local state MUST already be disabled, blocking auth & reconnect!
		midDev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !midDev.DisabledInProject || midDev.Status != MCPStatusDisabled || midDev.ConfigRev == beforeDev.ConfigRev {
			t.Fatalf("expected devops locally disabled while toggle RPC in flight, got %+v", midDev)
		}
		if _, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false); err == nil {
			t.Fatal("expected BeginMCPAuth to be blocked while disable RPC is in flight")
		}
		if _, _, err := mgr.ReconnectMCP(ctx, sess.ID, "devops"); err == nil {
			t.Fatal("expected ReconnectMCP to be blocked while disable RPC is in flight")
		}

		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-toggleDone; err != nil {
			t.Fatalf("ToggleMCP disable: %v", err)
		}

		afterDev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if afterDev.ConfigRev != midDev.ConfigRev {
			t.Fatalf("ToggleMCP double-bumped ConfigRev: during=%d after=%d", midDev.ConfigRev, afterDev.ConfigRev)
		}
	})

	// 2. Failed QueryMCPStatus after successful mcp_toggle MUST NOT silently return nil!
	t.Run("failed_query_after_toggle_returns_error", func(t *testing.T) {
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "fail_status_after_toggle")

		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-toggle-qerr", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		snap, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false)
		if err == nil {
			t.Fatal("expected non-nil error when post-toggle QueryMCPStatus fails")
		}
		if snap.LastError == "" {
			t.Fatalf("expected LastError populated on post-toggle query failure: %+v", snap)
		}
	})
}

func TestP11ParseClaudeMCPAuthHintNoFalsePositives(t *testing.T) {
	falsePositives := []struct {
		name     string
		toolName string
		errText  string
	}{
		{"bash_mentions_mcp_server_403", "Bash", "mcp server linear returned HTTP 403 Forbidden"},
		{"read_mentions_mcp_server_401", "Read", "mcp server devops: HTTP 401 OAuth token expired"},
		{"go_test_mentions_mcp_server", "go_test_run", "FAIL: mcp server billing 403 insufficient_scope"},
		{"line_403_in_mcp_tool", "mcp__linear__get_issue", "parse error at line 403: unexpected EOF"},
		{"issue_hash_403_in_mcp_tool", "mcp__linear__get_issue", "issue #403 was not found in project"},
		{"port_5403_in_mcp_tool", "mcp__linear__get_issue", "dial tcp 127.0.0.1:5403: connection refused on port 5403"},
		{"duration_4030ms_in_mcp_tool", "mcp__linear__get_issue", "request timed out after 4030ms"},
		{"missing_api_key_param_without_401", "mcp__billing__create_customer", "validation error: missing parameter: api_key"},
		{"invalid_api_key_format_without_401", "mcp__billing__create_customer", "invalid argument: api_key must be UUID"},
		{"exit_code_403_without_http", "mcp__linear__run", "subprocess failed with exit code 403"},
	}
	for _, tc := range falsePositives {
		t.Run(tc.name, func(t *testing.T) {
			if h, ok := ParseClaudeMCPAuthHint(tc.toolName, tc.errText); ok {
				t.Fatalf("expected NO hint for (%q, %q), got %+v", tc.toolName, tc.errText, h)
			}
		})
	}

	// True positives must continue to classify cleanly.
	if h, ok := ParseClaudeMCPAuthHint("", "mcp server linear returned HTTP 403 Forbidden"); !ok || h.ServerName != "linear" || h.ErrorKind != MCPErrorForbidden403 {
		t.Fatalf("expected empty toolName fallback to match explicit HTTP 403: (%+v, %v)", h, ok)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__linear__list", "status code: 403 missing scope: read:issues"); !ok || h.ErrorKind != MCPErrorForbidden403 {
		t.Fatalf("expected status code 403 match: (%+v, %v)", h, ok)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__billing__get", "HTTP/1.1 401: invalid x-api-key"); !ok || h.ErrorKind != MCPErrorStaticHeader401 {
		t.Fatalf("expected HTTP/1.1 401 static header match: (%+v, %v)", h, ok)
	}
}

func TestP12StaleEventsRefreshOrderingHonestSuccessAndACPEmptyMount(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	// 1. Stale EventSessionInit from old proc / switched backend dropped; explicit [] clears; omitted preserves; malformed preserves + sets LastError.
	t.Run("event_origin_empty_omitted_and_malformed_mcp_servers", func(t *testing.T) {
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		mgr.RegisterBackend(&OpenAICompatBackend{})

		sess := &Session{ID: "s-events", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		rt := mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		liveProcID := cb.SessionProcID(sess.ID)
		if liveProcID == "" {
			t.Fatal("expected live procID")
		}

		// (a) Stale EventSessionInit from wrong MCPProcID MUST be dropped!
		mgr.applyEvent(rt, len(sess.Messages)-1, Event{
			Kind:          EventSessionInit,
			MCPProcID:     "old-dead-proc-id",
			HasMCPServers: true,
			MCPServers:    []MCPServerStatus{{Name: "ghost", Status: MCPStatusConnected}},
		}, nil)
		if _, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "ghost", false); ok {
			t.Fatal("stale EventSessionInit from old proc polluted mcpRuntime")
		}

		// (b) Omitted mcp_servers (HasMCPServers == false) MUST preserve existing devops!
		p := newClaudeStreamParser(func(ev Event) { mgr.applyEvent(rt, len(sess.Messages)-1, ev, nil) })
		p.procID = liveProcID
		p.FeedLine(`{"type":"system","subtype":"init","session_id":"cli-mcp-sess-1"}`)
		if _, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false); !ok {
			t.Fatal("omitted mcp_servers should preserve existing external servers")
		}

		// (c) Malformed mcp_servers preserves existing servers AND records LastError!
		p.FeedLine(`{"type":"system","subtype":"init","session_id":"cli-mcp-sess-1","mcp_servers":"corrupted"}`)
		malSnap := mgr.MCPSnapshot(sess.ID)
		if _, ok := findMCPServer(malSnap.Servers, "devops", false); !ok {
			t.Fatal("malformed mcp_servers must preserve existing servers")
		}
		if malSnap.LastError == "" {
			t.Fatalf("malformed mcp_servers must record LastError: %+v", malSnap)
		}

		// (d) Explicit `"mcp_servers": []` (HasMCPServers == true) MUST clear stale external servers!
		p.FeedLine(`{"type":"system","subtype":"init","session_id":"cli-mcp-sess-1","mcp_servers":[]}`)
		clearedSnap := mgr.MCPSnapshot(sess.ID)
		if _, ok := findMCPServer(clearedSnap.Servers, "devops", false); ok {
			t.Fatalf("explicit empty mcp_servers: [] must clear old external servers: %+v", clearedSnap.Servers)
		}
		if _, ok := findMCPServer(clearedSnap.Servers, "gode", true); !ok {
			t.Fatalf("built-in gode must remain present after clearing external servers: %+v", clearedSnap.Servers)
		}

		// (e) Stale event after backend switch (contextChanged) MUST be dropped!
		mgr.mu.Lock()
		rt.Running = true
		mgr.mu.Unlock()
		mgr.UpdateSession(sess.ID, func(s *Session) {
			s.BackendID = "openai"
			s.BackendKind = BackendOpenAICompat
		})
		mgr.applyEvent(rt, len(sess.Messages)-1, Event{
			Kind:          EventSessionInit,
			MCPProcID:     liveProcID,
			HasMCPServers: true,
			MCPServers:    []MCPServerStatus{{Name: "leaked", Status: MCPStatusConnected}},
		}, nil)
		if _, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "leaked", false); ok {
			t.Fatal("stale EventSessionInit after backend switch polluted new backend snapshot")
		}
	})

	// 2. MCPSnapshot never stamps new procID onto stale servers from an old proc; static fallback preserves authorized-pending-reload and drops if live proc starts.
	t.Run("snapshot_proc_honesty_and_static_fallback_preserves_authorized_pending_reload", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"devops":{"type":"http","url":"https://devops.example/mcp"}}}`), 0o600)

		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = home
		defer mgr.Close()
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)

		sess := &Session{ID: "s-static-preserve", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if _, err := mgr.RefreshMCPStatus(ctx, sess.ID); err != nil {
			t.Fatalf("initial static refresh: %v", err)
		}
		b, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, b, 0, nil); err != nil {
			t.Fatalf("CompleteMCPAuth no proc: %v", err)
		}
		// Subsequent static refresh MUST preserve authorized-pending-reload (NOT overwrite with pending!).
		refreshed, err := mgr.RefreshMCPStatus(ctx, sess.ID)
		if err != nil {
			t.Fatalf("second static refresh: %v", err)
		}
		if dev, ok := findMCPServer(refreshed.Servers, "devops", false); !ok || dev.Status != MCPStatusAuthorizedPendingReload {
			t.Fatalf("static refresh overwrote authorized-pending-reload: %+v", dev)
		}

		// Now start a live proc -> if old snapshot had oldProcID="old-proc", MCPSnapshot must NOT stamp new procID onto old-proc's servers!
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "start proc", nil); err != nil {
			t.Fatalf("start proc turn: %v", err)
		}
		liveID := cb.SessionProcID(sess.ID)
		mgr.mu.Lock()
		mgr.mcpRuntime[sess.ID].ProcInstanceID = "stale-proc-99"
		for i := range mgr.mcpRuntime[sess.ID].Servers {
			if mgr.mcpRuntime[sess.ID].Servers[i].Name == "devops" {
				mgr.mcpRuntime[sess.ID].Servers[i].Status = MCPStatusConnected
			}
		}
		mgr.mu.Unlock()
		honest := mgr.MCPSnapshot(sess.ID)
		if honest.ProcInstanceID == liveID {
			t.Fatalf("MCPSnapshot blindly overwrote ProcInstanceID %q onto stale snapshot!", liveID)
		}
		if dev, _ := findMCPServer(honest.Servers, "devops", false); dev.Status == MCPStatusConnected {
			t.Fatalf("MCPSnapshot must mark old-proc connected server stale, got %+v", dev)
		}
	})

	// 3. Honest Success: ReconnectMCP & CompleteMCPAuth return error when server still failed or missing!
	t.Run("honest_reconnect_and_complete_auth_error_on_still_failed_or_missing", func(t *testing.T) {
		// 3a: ReconnectMCP when server stays failed after reconnect -> error!
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "reconnect_stays_failed")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "failed")
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-honest-fail", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init: %v", err)
		}
		if _, _, err := mgr.ReconnectMCP(ctx, sess.ID, "devops"); err == nil {
			t.Fatal("ReconnectMCP must return error when server remains failed after reconnect")
		}

		// 3b: CompleteMCPAuth when post-login QueryMCPStatus returns empty [] (target missing) -> non-nil error!
		t.Setenv("FAKE_CLAUDE_MODE", "empty_status_on_ctrl")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
		mgr2 := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr2.Close()
		cb2 := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr2.RegisterBackend(cb2)
		sess2 := &Session{ID: "s-honest-empty", WorkspaceRoot: ws, BackendID: cb2.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr2.PutSession(sess2)
		if err := mgr2.SendPromptWait(ctx, sess2, cb2.ID(), "init", nil); err != nil {
			t.Fatalf("init2: %v", err)
		}
		b, _, _, err := mgr2.BeginMCPAuth(sess2.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		_, note, err := mgr2.CompleteMCPAuth(ctx, b, 0, nil)
		if err == nil {
			t.Fatalf("CompleteMCPAuth must NOT report success when target is missing from post-reconnect mcp_status (note=%q)", note)
		}
		if strings.Contains(note, "已完成授权并重新连接") {
			t.Fatalf("CompleteMCPAuth lied with connected note when target missing: %q", note)
		}
	})

	// 4. Built-in "gode" on ACP MUST NOT infer connected when mcpTransport == "" (empty mount fallback)!
	t.Run("acp_empty_mcp_mount_marks_builtin_gode_failed", func(t *testing.T) {
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":        "1",
					"FAKE_CODEX_ACP_REJECT_ALL_MCP": "1",
				},
			},
		}
		mgr.RegisterBackend(ab)
		mgr.mcpCodexBin = exe
		t.Setenv("GO_WANT_FAKE_CODEX_MCP", "1")
		sess := &Session{ID: "s-acp-empty", WorkspaceRoot: ws, BackendID: ab.ID(), BackendKind: BackendACP, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPrompt(sess, ab.ID(), "hi", nil, false); err != nil {
			t.Fatalf("SendPrompt ACP empty mount: %v", err)
		}
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && mgr.IsRunning(sess.ID) {
			time.Sleep(10 * time.Millisecond)
		}
		if mgr.IsRunning(sess.ID) || ab.SessionProcID(sess.ID) == "" {
			t.Fatalf("expected live persistent ACP proc after interactive SendPrompt (running=%v procID=%q)", mgr.IsRunning(sess.ID), ab.SessionProcID(sess.ID))
		}
		attached, transport := ab.SessionMCPAttached(sess.ID)
		if attached || transport != "" {
			t.Fatalf("expected unmounted ACP session, got attached=%v transport=%q", attached, transport)
		}
		// Even before RefreshMCPStatus, MCPSnapshot must report built-in gode as failed/未挂载.
		preSnap := mgr.MCPSnapshot(sess.ID)
		if godePre, ok := findMCPServer(preSnap.Servers, "gode", true); !ok || godePre.Status != MCPStatusFailed || !strings.Contains(godePre.ErrorDetail, "未挂载") {
			t.Fatalf("expected pre-refresh MCPSnapshot built-in gode marked failed/未挂载, got %+v (ok=%v)", godePre, ok)
		}
		snap, err := mgr.RefreshMCPStatus(ctx, sess.ID)
		if err != nil {
			t.Fatalf("RefreshMCPStatus ACP: %v", err)
		}
		godeSrv, ok := findMCPServer(snap.Servers, "gode", true)
		if !ok || godeSrv.Status != MCPStatusFailed || !strings.Contains(godeSrv.ErrorDetail, "未挂载") {
			t.Fatalf("expected built-in gode marked failed/未挂载 on empty ACP mount, got %+v (ok=%v)", godeSrv, ok)
		}
	})

	// 5. Out-of-order late RefreshMCPStatus (reqSeq < LastRefreshSeq) is dropped cleanly;
	// and static fallback is dropped when a live proc starts concurrently!
	t.Run("out_of_order_refresh_and_static_fallback_dropped_on_live_proc", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "state")
		_ = os.WriteFile(stateFile, []byte("readded"), 0o600)
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "slow_ctrl")
		t.Setenv("FAKE_CLAUDE_STATE_FILE", stateFile)

		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-order", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		rt := mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		liveProcID := cb.SessionProcID(sess.ID)

		// Launch slow RefreshMCPStatus #1 (takes ~180ms, returns devops=needs-auth).
		slowDone := make(chan error, 1)
		go func() {
			_, err := mgr.RefreshMCPStatus(ctx, sess.ID)
			slowDone <- err
		}()
		time.Sleep(30 * time.Millisecond)

		// While #1 is in flight, fold a NEWER live event setting devops=connected (advancing LastRefreshSeq!).
		mgr.applyEvent(rt, len(sess.Messages)-1, Event{
			Kind:          EventMCPStatus,
			MCPProcID:     liveProcID,
			HasMCPServers: true,
			MCPServers: []MCPServerStatus{
				{Name: "devops", Status: MCPStatusConnected, Transport: "http", Scope: "user"},
			},
		}, nil)

		if err := <-slowDone; err != nil {
			t.Fatalf("slow RefreshMCPStatus: %v", err)
		}
		// Stale slow refresh #1 MUST have been dropped so devops stays connected!
		afterSnap := mgr.MCPSnapshot(sess.ID)
		if dev, ok := findMCPServer(afterSnap.Servers, "devops", false); !ok || dev.Status != MCPStatusConnected {
			t.Fatalf("out-of-order stale RefreshMCPStatus overwrote newer live state: %+v", dev)
		}

		// Now verify static fallback (!origActive) is deterministically DROPPED if a live
		// Claude proc starts concurrently before static fallback commits!
		home := t.TempDir()
		proj := t.TempDir()
		_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"stale-static":{"type":"http","url":"https://stale.example/mcp"}}}`), 0o600)
		t.Setenv("FAKE_CLAUDE_MODE", "")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "connected")
		mgr2 := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr2.Close()
		mgr2.mcpHomeDir = home
		cb2 := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr2.RegisterBackend(cb2)
		sess2 := &Session{ID: "s-static-race", WorkspaceRoot: proj, BackendID: cb2.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr2.PutSession(sess2)

		var hookOnce sync.Once
		mgr2.mcpStaticReadHook = func() {
			hookOnce.Do(func() {
				// Live Claude proc starts and initializes while static fallback is in flight!
				_ = mgr2.SendPromptWait(ctx, sess2, cb2.ID(), "go live", nil)
			})
		}
		resSnap, err := mgr2.RefreshMCPStatus(ctx, sess2.ID)
		if err != nil {
			t.Fatalf("RefreshMCPStatus during live start: %v", err)
		}
		if _, leaked := findMCPServer(resSnap.Servers, "stale-static", false); leaked {
			t.Fatalf("static fallback MUST be dropped when live proc started concurrently: %+v", resSnap.Servers)
		}
		if dev, ok := findMCPServer(resSnap.Servers, "devops", false); !ok || dev.Status != MCPStatusConnected {
			t.Fatalf("live proc devops status must be preserved after dropped static fallback: %+v", resSnap.Servers)
		}
	})
}

func TestP13ClaudeTurnEndBacklogWakesReaderAndWriteCloseRaceFree(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// 1. Turn-end backlog (> 128 lines after `result`) wakes blocked reader on `setTurnActive(false)`
	// so `control_response` for `QueryMCPStatus` NEVER stalls or deadlocks!
	t.Run("turn_end_backlog_wakes_reader", func(t *testing.T) {
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "turn_end_backlog")
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		defer cb.Close()

		if err := cb.RunTurn(ctx, TurnRequest{SessionID: "s-backlog", PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		// Immediately query MCP status right after turn ends while >128 post-result lines are buffered.
		qCtx, qCancel := context.WithTimeout(ctx, 2*time.Second)
		defer qCancel()
		srvs, procID, err := cb.QueryMCPStatus(qCtx, "s-backlog")
		if err != nil || procID == "" || len(srvs) == 0 {
			t.Fatalf("QueryMCPStatus stalled or failed after turn-end backlog: srvs=%+v procID=%q err=%v", srvs, procID, err)
		}
	})

	// 2. Concurrent writeLineCtx + close() has zero data races!
	t.Run("concurrent_write_and_close_race_free", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() {
			_, _ = io.Copy(io.Discard, pr)
		}()
		proc := &claudeSessionProc{
			stdin:     pw,
			stopCh:    make(chan struct{}),
			doneCh:    make(chan struct{}),
			writeGate: make(chan struct{}, 1),
		}
		close(proc.doneCh)

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					_ = proc.writeLineCtx(context.Background(), "hello\n")
				}
			}()
		}
		time.Sleep(5 * time.Millisecond)
		proc.close()
		wg.Wait()
	})
}

func TestP15CodexReloadDisableToolsTimeoutDropErrorTextWarmGenAndAuthStatus(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	// 1. ReloadMCP sets DisableTools: true (denies unexpected permission requests without prompting broker).
	t.Run("reload_disable_tools_cancels_permission", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "acp.log")
		broker := NewApprovalBroker(nil)
		ab := &ACPBackend{
			Broker: broker,
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":     "1",
					"FAKE_CODEX_ACP_LOG":         logFile,
					"FAKE_CODEX_ACP_RELOAD_MODE": "request_permission",
				},
			},
		}
		defer ab.Close()
		if err := ab.RunTurn(ctx, TurnRequest{SessionID: "s-perm", PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent, Approval: ApprovalReview}, func(Event) {}); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		if _, err := ab.ReloadMCP(ctx, "s-perm"); err != nil {
			t.Fatalf("ReloadMCP: %v", err)
		}
		rawLog, _ := os.ReadFile(logFile)
		if !strings.Contains(string(rawLog), `"outcome":"cancelled"`) {
			t.Fatalf("expected DisableTools=true to cancel permission request during ReloadMCP, got log:\n%s", rawLog)
		}
	})

	// 2. Slow ReloadMCP timeout sends cancel, drops proc if unconfirmed, and next RunTurn succeeds on fresh proc!
	t.Run("reload_timeout_drops_proc_and_next_turn_never_overlaps", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "acp.log")
		startedReload := filepath.Join(t.TempDir(), "reload_started")
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":        "1",
					"FAKE_CODEX_ACP_LOG":            logFile,
					"FAKE_CODEX_ACP_RELOAD_MODE":    "hang_ignore_cancel",
					"FAKE_CODEX_ACP_RELOAD_STARTED": startedReload,
				},
			},
		}
		defer ab.Close()
		if err := ab.RunTurn(ctx, TurnRequest{SessionID: "s-timeout", PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		oldProcID := ab.SessionProcID("s-timeout")
		shortCtx, shortCancel := context.WithTimeout(ctx, 120*time.Millisecond)
		defer shortCancel()
		if _, err := ab.ReloadMCP(shortCtx, "s-timeout"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded on hung ReloadMCP, got %v", err)
		}
		// Hung proc MUST have been dropped!
		if ab.SessionProcID("s-timeout") != "" {
			t.Fatalf("expected unconfirmed timed-out ReloadMCP proc to be dropped, still got %q", ab.SessionProcID("s-timeout"))
		}
		// Subsequent RunTurn MUST spawn a fresh proc and succeed cleanly!
		var gotText strings.Builder
		if err := ab.RunTurn(ctx, TurnRequest{SessionID: "s-timeout", PrimaryRoot: ws, Prompt: "after timeout", Mode: ModeAgent}, func(ev Event) {
			if ev.Kind == EventTextDelta {
				gotText.WriteString(ev.Text)
			}
		}); err != nil {
			t.Fatalf("next RunTurn after dropped reload failed: %v", err)
		}
		newProcID := ab.SessionProcID("s-timeout")
		if newProcID == "" || newProcID == oldProcID || !strings.Contains(gotText.String(), "chat ok") {
			t.Fatalf("expected fresh proc & clean reply: old=%q new=%q reply=%q", oldProcID, newProcID, gotText.String())
		}
	})

	// 3. ReloadMCP returning error text fails honestly AND Manager preserves pending reload state!
	t.Run("reload_error_text_fails_honestly", func(t *testing.T) {
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpCodexBin = exe
		defer mgr.Close()
		t.Setenv("GO_WANT_FAKE_CODEX_MCP", "1")
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":     "1",
					"FAKE_CODEX_ACP_RELOAD_MODE": "error_text",
				},
			},
		}
		mgr.RegisterBackend(ab)
		sess := &Session{ID: "s-errtext", WorkspaceRoot: ws, BackendID: ab.ID(), BackendKind: BackendACP, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPrompt(sess, ab.ID(), "init", nil, false); err != nil {
			t.Fatalf("init: %v", err)
		}
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && mgr.IsRunning(sess.ID) {
			time.Sleep(10 * time.Millisecond)
		}
		if mgr.IsRunning(sess.ID) || ab.SessionProcID(sess.ID) == "" {
			t.Fatalf("expected live persistent Codex ACP proc (running=%v procID=%q)", mgr.IsRunning(sess.ID), ab.SessionProcID(sess.ID))
		}
		if _, err := mgr.RefreshMCPStatus(ctx, sess.ID); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		b, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		if _, _, err := mgr.CompleteMCPAuth(ctx, b, 0, nil); err != nil {
			t.Fatalf("CompleteMCPAuth: %v", err)
		}
		snap, _, err := mgr.ReconnectMCP(ctx, sess.ID, "")
		if err == nil || !strings.Contains(err.Error(), "Failed to reconnect") {
			t.Fatalf("expected ReconnectMCP error mentioning adapter failure text, got %v", err)
		}
		if dev, ok := findMCPServer(snap.Servers, "devops", false); !ok || dev.Status != MCPStatusAuthorizedPendingReload {
			t.Fatalf("failed reload must NOT clear authorized-pending-reload: %+v", dev)
		}
	})

	// 4. ReloadMCP and RunTurn (including applyTurnConfig) are strictly serialized!
	t.Run("reload_and_run_turn_apply_config_serialized", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "acp.log")
		holdReload := filepath.Join(t.TempDir(), "release_reload")
		startedReload := filepath.Join(t.TempDir(), "reload_started")
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":          "1",
					"FAKE_CODEX_ACP_LOG":              logFile,
					"FAKE_CODEX_ACP_RELOAD_HOLD_FILE": holdReload,
					"FAKE_CODEX_ACP_RELOAD_STARTED":   startedReload,
				},
			},
		}
		defer ab.Close()
		if err := ab.RunTurn(ctx, TurnRequest{SessionID: "s-ser", PrimaryRoot: ws, Prompt: "init", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("init: %v", err)
		}
		reloadDone := make(chan error, 1)
		go func() {
			_, err := ab.ReloadMCP(ctx, "s-ser")
			reloadDone <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedReload); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(startedReload); err != nil {
			t.Fatal("timed out waiting for reload to start")
		}
		turnDone := make(chan error, 1)
		go func() {
			// Pass ModePlan so applyTurnConfig sends session/set_mode!
			turnDone <- ab.RunTurn(ctx, TurnRequest{SessionID: "s-ser", PrimaryRoot: ws, Prompt: "next", Mode: ModePlan}, func(Event) {})
		}()
		time.Sleep(80 * time.Millisecond)
		_ = os.WriteFile(holdReload, []byte("go"), 0o600)
		if err := <-reloadDone; err != nil {
			t.Fatalf("ReloadMCP: %v", err)
		}
		if err := <-turnDone; err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		rawLog, _ := os.ReadFile(logFile)
		logStr := string(rawLog)
		idxReloadDone := strings.Index(logStr, "reload_done")
		idxConfigAfter := strings.LastIndex(logStr, "config:session/set_mode")
		if idxReloadDone < 0 || idxConfigAfter < idxReloadDone {
			t.Fatalf("RunTurn applyTurnConfig ran BEFORE ReloadMCP finished!\nlog:\n%s", logStr)
		}
	})

	// 5. warmGen rejects stale pre-warmed proc when DropWarmProc() fires mid-ProbeCapabilities!
	t.Run("warm_gen_discards_stale_probe_after_drop_warm_proc", func(t *testing.T) {
		probeHold := filepath.Join(t.TempDir(), "probe_release")
		probeStarted := filepath.Join(t.TempDir(), "probe_started")
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":         "1",
					"FAKE_CODEX_ACP_PROBE_HOLD_FILE": probeHold,
					"FAKE_CODEX_ACP_PROBE_STARTED":   probeStarted,
				},
			},
		}
		defer ab.Close()

		probeDone := make(chan error, 1)
		go func() {
			probeDone <- ab.ProbeCapabilities(ctx, ws)
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(probeStarted); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(probeStarted); err != nil {
			t.Fatal("timed out waiting for ProbeCapabilities to start")
		}
		// Fire DropWarmProc while ProbeCapabilities is in flight!
		ab.DropWarmProc()
		_ = os.WriteFile(probeHold, []byte("go"), 0o600)
		if err := <-probeDone; err != nil {
			t.Fatalf("ProbeCapabilities: %v", err)
		}
		ab.mu.Lock()
		warm := ab.warmProc
		ab.mu.Unlock()
		if warm != nil {
			t.Fatalf("stale pre-warmed proc overwrote b.warmProc after DropWarmProc!")
		}
	})

	// 6. QueryCodexMCPConfigList parses auth_status strictly on allowlist.
	t.Run("codex_auth_status_allowlist", func(t *testing.T) {
		t.Setenv("GO_WANT_FAKE_CODEX_MCP", "1")
		t.Setenv("FAKE_CODEX_LIST_JSON", `[
  {"name":"no-oauth","enabled":true,"auth_status":"unsupported","transport":{"type":"http","url":"https://a.example/mcp"}},
  {"name":"hdr-srv","enabled":true,"auth_status":"bearer_token","transport":{"type":"http","url":"https://b.example/mcp"}},
  {"name":"oauth-need","enabled":true,"auth_status":"not_logged_in","transport":{"type":"http","url":"https://c.example/mcp"}},
  {"name":"oauth-ok","enabled":true,"auth_status":"logged_in","transport":{"type":"http","url":"https://d.example/mcp"}},
  {"name":"unknown-srv","enabled":true,"transport":{"type":"http","url":"https://e.example/mcp"}}
]`)
		srvs, err := QueryCodexMCPConfigList(ctx, exe, ws, nil)
		if err != nil {
			t.Fatalf("QueryCodexMCPConfigList: %v", err)
		}
		s1, _ := findMCPServer(srvs, "no-oauth", false)
		if s1.AuthMode != MCPAuthNone {
			t.Fatalf("unsupported auth_status must map to MCPAuthNone: %+v", s1)
		}
		if ok, _ := CheckMCPActionCapability(s1, BackendACP, "auth"); ok {
			t.Fatalf("unsupported auth_status must block OAuth login: %+v", s1)
		}
		s2, _ := findMCPServer(srvs, "hdr-srv", false)
		if s2.AuthMode != MCPAuthHeader {
			t.Fatalf("bearer_token must map to MCPAuthHeader: %+v", s2)
		}
		if ok, _ := CheckMCPActionCapability(s2, BackendACP, "auth"); ok {
			t.Fatalf("bearer_token must block OAuth login: %+v", s2)
		}
		s3, _ := findMCPServer(srvs, "oauth-need", false)
		if s3.AuthMode != MCPAuthOAuth || s3.Status != MCPStatusNeedsAuth {
			t.Fatalf("not_logged_in must map to oauth+needs-auth: %+v", s3)
		}
		s4, _ := findMCPServer(srvs, "oauth-ok", false)
		if s4.AuthMode != MCPAuthOAuth || s4.Status != MCPStatusConfiguredUnknown {
			t.Fatalf("logged_in must map to oauth+configured-unknown: %+v", s4)
		}
		s5, _ := findMCPServer(srvs, "unknown-srv", false)
		if s5.AuthMode != "" {
			t.Fatalf("omitted auth_status on remote HTTP must stay empty: %+v", s5)
		}
		if ok, caveat := CheckMCPActionCapability(s5, BackendACP, "auth"); !ok || caveat == "" {
			t.Fatalf("unknown auth_status should return caveat note, got (%v, %q)", ok, caveat)
		}
	})
}

func TestP18ReadStaticClaudeMCPServersMalformedSiblingsAndSlashHint(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()

	// Historical sibling projects contain malformed JSON types that would break full struct decoding;
	// active project MUST still parse cleanly with zero errors!
	claudeJSON := `{
  "mcpServers": {
    "user-ok": { "type": "http", "url": "https://user.example/mcp" }
  },
  "projects": {
    "/old/broken/project-1": "not-even-an-object",
    "/old/broken/project-2": {
      "mcpServers": ["wrong", "array", "type"],
      "disabledMcpServers": 12345
    },
    ` + fmt.Sprintf("%q", proj) + `: {
      "mcpServers": {
        "active-local": { "type": "http", "url": "https://active.example/mcp" }
      },
      "disabledMcpServers": ["user-ok"]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(claudeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, err := ReadStaticClaudeMCPServers(home, proj)
	if err != nil {
		t.Fatalf("expected malformed sibling projects to be skipped cleanly, got err: %v", err)
	}
	if s, ok := findMCPServer(servers, "active-local", false); !ok || s.Scope != "local" || s.Status != MCPStatusPending {
		t.Fatalf("expected active-local parsed cleanly, got %+v (ok=%v)", s, ok)
	}
	if s, ok := findMCPServer(servers, "user-ok", false); !ok || !s.DisabledInProject || s.Status != MCPStatusDisabled {
		t.Fatalf("expected user-ok disabled in active project, got %+v (ok=%v)", s, ok)
	}

	// Corrupted top-level ~/.claude.json returns explicit warning error while still reading valid .mcp.json!
	badHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(badHome, ".claude.json"), []byte(`{corrupted json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), []byte(`{"mcpServers":{"proj-ok":{"type":"http","url":"https://p.example/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	partial, readErr := ReadStaticClaudeMCPServers(badHome, proj)
	if readErr == nil {
		t.Fatal("expected non-nil warning error for corrupted ~/.claude.json")
	}
	if _, ok := findMCPServer(partial, "proj-ok", false); !ok {
		t.Fatalf("expected valid .mcp.json server still returned despite bad ~/.claude.json: %+v", partial)
	}

	// Verify /mcp slash command ArgsHint includes settings.
	var foundSettings bool
	for _, cmd := range BuiltinSlashCommands() {
		if cmd.Name == "mcp" && strings.Contains(cmd.ArgsHint, "settings") {
			foundSettings = true
		}
	}
	if !foundSettings {
		t.Fatal("expected /mcp BuiltinSlashCommands ArgsHint to include settings")
	}
}

func TestR4CodexReloadNoteParsingCancelCrashAndProbeCapabilities(t *testing.T) {
	exe := testExecutable(t)
	ws := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	// 1. Unit tests for structured line-by-line acpReloadTextIndicatesFailure.
	t.Run("structured_reload_text_classifier", func(t *testing.T) {
		okCases := []struct {
			name string
			text string
		}{
			{
				name: "codex_acp_2_10_0_real_reload_note",
				text: "MCP servers reloaded.\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed.",
			},
			{
				name: "codex_acp_2_10_0_ready_list_with_note",
				text: "MCP servers reloaded:\n- devops: ready (3 tools)\n- error-tracker: ready (2 tools)\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed.",
			},
			{
				name: "empty_list_with_note",
				text: "No MCP servers configured.\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed.",
			},
			{
				name: "still_starting_with_note",
				text: "MCP servers reloaded.\n- devops: starting\n- linear: still starting\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed.",
			},
			{
				name: "zero_errors_summary",
				text: "MCP servers reloaded (2 ready, 0 failed).",
			},
			{
				name: "empty_text",
				text: "",
			},
		}
		for _, tc := range okCases {
			t.Run("ok_"+tc.name, func(t *testing.T) {
				if failed, reason := acpReloadTextIndicatesFailure(tc.text); failed {
					t.Fatalf("expected success for %q, got failure reason=%q", tc.text, reason)
				}
			})
		}

		failCases := []struct {
			name string
			text string
		}{
			{
				name: "explicit_error_prefix",
				text: "Error: unable to reload MCP servers",
			},
			{
				name: "explicit_failed_to_prefix",
				text: "Failed to reconnect MCP server devops: timeout",
			},
			{
				name: "unknown_command",
				text: "/mcp reconnect: unknown command",
			},
			{
				name: "not_supported",
				text: "Not supported in current ACP session",
			},
			{
				name: "partial_per_server_failure_with_note",
				text: "MCP servers reloaded.\n- devops: ready (3 tools)\n- jira: failed (connection refused)\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed.",
			},
			{
				name: "cross_mark_per_server_failure",
				text: "✗ jira: unauthorized\n- devops: ready",
			},
			{
				name: "server_colon_error",
				text: "jira: error: handshake failed",
			},
			{
				name: "failed_section_bullets",
				text: "MCP servers reloaded.\nFailed servers:\n- jira: timeout\nNote: /mcp reconnect only restarts servers that failed, stopped, or changed.",
			},
			{
				name: "nonzero_failed_summary",
				text: "MCP servers reloaded (1 ready, 1 failed).",
			},
		}
		for _, tc := range failCases {
			t.Run("fail_"+tc.name, func(t *testing.T) {
				if failed, reason := acpReloadTextIndicatesFailure(tc.text); !failed || reason == "" {
					t.Fatalf("expected failure with reason for %q, got (%v, %q)", tc.text, failed, reason)
				}
			})
		}
	})

	// 2. End-to-end ReloadMCP with real codex-acp 2.10.0 formats (success, partial failure, empty, still-starting, refusal).
	runReload := func(t *testing.T, reloadMode string) (string, error) {
		t.Helper()
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":     "1",
					"FAKE_CODEX_ACP_RELOAD_MODE": reloadMode,
				},
			},
		}
		defer ab.Close()
		if err := ab.RunTurn(ctx, TurnRequest{SessionID: "s-r4-" + reloadMode, PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("init turn (%s): %v", reloadMode, err)
		}
		return ab.ReloadMCP(ctx, "s-r4-"+reloadMode)
	}

	t.Run("e2e_real_reload_note_succeeds", func(t *testing.T) {
		out, err := runReload(t, "real_reload_note")
		if err != nil {
			t.Fatalf("real codex-acp 2.10.0 RELOAD_NOTE must succeed, got err=%v", err)
		}
		if !strings.Contains(out, "servers that failed, stopped, or changed") {
			t.Fatalf("expected full reload note preserved in output, got %q", out)
		}
	})

	t.Run("e2e_empty_list_and_still_starting_succeed", func(t *testing.T) {
		if _, err := runReload(t, "empty_list"); err != nil {
			t.Fatalf("empty MCP list reload must succeed, got %v", err)
		}
		if out, err := runReload(t, "still_starting"); err != nil || !strings.Contains(out, "still starting") {
			t.Fatalf("still-starting reload must succeed cleanly, got out=%q err=%v", out, err)
		}
	})

	t.Run("e2e_partial_failure_and_refusal_stop_reason_fail", func(t *testing.T) {
		if _, err := runReload(t, "partial_failure"); err == nil || !strings.Contains(err.Error(), "jira") {
			t.Fatalf("partial per-server failure must return error naming jira, got %v", err)
		}
		if _, err := runReload(t, "stop_reason_refusal"); err == nil || !strings.Contains(err.Error(), "refusal") {
			t.Fatalf("stopReason=refusal must fail reload, got %v", err)
		}
	})

	// 3. Go/MyGo P2 #2: adapter crashing during 500ms cancel grace window MUST drop proc.
	t.Run("crash_during_cancel_grace_drops_proc", func(t *testing.T) {
		startedReload := filepath.Join(t.TempDir(), "started")
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":        "1",
					"FAKE_CODEX_ACP_RELOAD_MODE":    "crash_on_cancel",
					"FAKE_CODEX_ACP_RELOAD_STARTED": startedReload,
				},
			},
		}
		defer ab.Close()
		if err := ab.RunTurn(ctx, TurnRequest{SessionID: "s-crash-cancel", PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		reloadCtx, reloadCancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() {
			_, err := ab.ReloadMCP(reloadCtx, "s-crash-cancel")
			errCh <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedReload); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(startedReload); err != nil {
			t.Fatal("timed out waiting for reload to start")
		}
		reloadCancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		ab.mu.Lock()
		_, stillMapped := ab.procs["s-crash-cancel"]
		ab.mu.Unlock()
		if stillMapped || ab.SessionProcID("s-crash-cancel") != "" {
			t.Fatalf("crashed proc during cancel grace MUST be dropped from b.procs (stillMapped=%v)", stillMapped)
		}
	})

	// 4. Codex P1-5: stale ProbeCapabilities discarded by DropWarmProc must NOT publish Connected probeStatus;
	// and absent mcpCapabilities defaults to stdio-only (skips HTTP).
	t.Run("p1_5_stale_probe_no_connected_status_and_absent_caps_stdio_only", func(t *testing.T) {
		probeHold := filepath.Join(t.TempDir(), "probe_release")
		probeStarted := filepath.Join(t.TempDir(), "probe_started")
		ab := &ACPBackend{
			Info: DiscoveredACP{
				ID:     "acp:codex-acp",
				Name:   "Codex (ACP)",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":         "1",
					"FAKE_CODEX_ACP_PROBE_HOLD_FILE": probeHold,
					"FAKE_CODEX_ACP_PROBE_STARTED":   probeStarted,
				},
			},
		}
		defer ab.Close()

		probeDone := make(chan error, 1)
		go func() {
			probeDone <- ab.ProbeCapabilities(ctx, ws)
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(probeStarted); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		ab.DropWarmProc()
		_ = os.WriteFile(probeHold, []byte("go"), 0o600)
		if err := <-probeDone; err != nil {
			t.Fatalf("ProbeCapabilities: %v", err)
		}
		if st := ab.ProbeStatus(); st.Connected || st.Probed {
			t.Fatalf("stale discarded warm proc MUST NOT publish Connected probeStatus: %+v", st)
		}

		// Absent mcpCapabilities with GatewayURL+InternalToken configured must default to stdio-only (no HTTP attempt).
		logFile := filepath.Join(t.TempDir(), "stdio-only.log")
		abStdio := &ACPBackend{
			GatewayURL:     "http://127.0.0.1:19999/mcp",
			InternalToken:  "tok-secret",
			GodeBinaryPath: "/usr/local/bin/gode",
			Info: DiscoveredACP{
				ID:     "acp:stdio-only",
				Name:   "Stdio Only ACP",
				Binary: "codex-acp",
				Path:   exe,
				Env: map[string]string{
					"GO_WANT_FAKE_CODEX_ACP":       "1",
					"FAKE_CODEX_ACP_OMIT_MCP_CAPS": "1",
					"FAKE_CODEX_ACP_LOG":           logFile,
				},
			},
		}
		defer abStdio.Close()
		if err := abStdio.ProbeCapabilities(ctx, ws); err != nil {
			t.Fatalf("ProbeCapabilities stdio-only: %v", err)
		}
		if caps := abStdio.MCPCapabilities(); !caps.Probed || caps.HTTP || caps.SSE {
			t.Fatalf("absent mcpCapabilities must default to HTTP=false SSE=false, got %+v", caps)
		}
		if st := abStdio.ProbeStatus(); !st.Connected || st.MCPTransport != "stdio" {
			t.Fatalf("absent mcpCapabilities must attach via stdio, got %+v", st)
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "session_new_mcp:http") {
			t.Fatalf("absent mcpCapabilities MUST NOT attempt HTTP MCP mount, got log:\n%s", rawLog)
		}
	})
}

func TestR5CompleteMCPAuthErrorNotifyNoDataRaceAndConsistentMessage(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name     string
		mode     string
		wantSub  string
		checkErr func(t *testing.T, out MCPSessionSnapshot, note string)
	}{
		{
			name:    "recErr_notify_mutates_config_concurrently",
			mode:    "fail_reconnect",
			wantSub: "reconnect refused: upstream unavailable",
			checkErr: func(t *testing.T, out MCPSessionSnapshot, note string) {
				t.Helper()
				dev, ok := findMCPServer(out.Servers, "devops", false)
				if !ok || !strings.Contains(dev.ErrorDetail, "reconnect refused") {
					t.Fatalf("returned snapshot missing ErrorDetail: %+v", dev)
				}
				if !strings.Contains(note, dev.ErrorDetail) {
					t.Fatalf("returned note %q inconsistent with returned snapshot ErrorDetail %q", note, dev.ErrorDetail)
				}
			},
		},
		{
			name:    "qErr_notify_mutates_refresh_concurrently",
			mode:    "fail_status_on_ctrl",
			wantSub: "status query failed",
			checkErr: func(t *testing.T, out MCPSessionSnapshot, note string) {
				t.Helper()
				if !strings.Contains(out.LastError, "status query failed") {
					t.Fatalf("returned snapshot missing LastError: %+v", out)
				}
				if !strings.Contains(note, out.LastError) {
					t.Fatalf("returned note %q inconsistent with returned snapshot LastError %q", note, out.LastError)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
			t.Setenv("FAKE_CLAUDE_MODE", tc.mode)
			ws := t.TempDir()

			var (
				mgr           *Manager
				watchVerify   atomic.Bool
				verifyingSeen atomic.Bool
				triggered     atomic.Bool
				wg            sync.WaitGroup
			)
			mgr = NewManager(nil, NewSessionStore(t.TempDir()), func() {
				if !watchVerify.Load() {
					return
				}
				// The init turn's last notify may arrive during the verification,
				// so wait for its end rather than for the next notify.
				if dev, ok := findMCPServer(mgr.MCPSnapshot("s-r5").Servers, "devops", false); ok && dev.AuthOp != nil && dev.AuthOp.Stage == "verifying" {
					verifyingSeen.Store(true)
					return
				}
				if !verifyingSeen.Load() || !triggered.CompareAndSwap(false, true) {
					return
				}
				// Synchronously overwrite ErrorDetail/Status via NotifyMCPConfigNodesChanged
				// AND concurrently trigger RefreshMCPStatus right inside CompleteMCPAuth's m.notify()!
				mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
					{ClientID: "claude", Scope: "user", RawName: "devops"},
				})
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = mgr.RefreshMCPStatus(ctx, "s-r5")
				}()
			})
			defer func() {
				wg.Wait()
				mgr.Close()
			}()

			cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
			mgr.RegisterBackend(cb)
			sess := &Session{ID: "s-r5", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
			mgr.PutSession(sess)
			if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
				t.Fatalf("init turn: %v", err)
			}
			binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
			if err != nil {
				t.Fatalf("BeginMCPAuth: %v", err)
			}

			// Arm verification observer right before CompleteMCPAuth enters Step 2.
			watchVerify.Store(true)

			out, note, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			wg.Wait()
			if err == nil {
				t.Fatalf("expected CompleteMCPAuth error in mode %s", tc.mode)
			}
			if !triggered.Load() {
				t.Fatal("expected notify callback to trigger during CompleteMCPAuth error path")
			}
			if !strings.Contains(note, tc.wantSub) {
				t.Fatalf("expected note to contain %q, got %q", tc.wantSub, note)
			}
			tc.checkErr(t, out, note)
		})
	}
}

func TestR6DelayedRefreshDiscardedAfterInPlaceMutations(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	setupGatedClaude := func(t *testing.T) (*Manager, *ClaudeCLIBackend, *Session, string, string) {
		t.Helper()
		sigFile := filepath.Join(t.TempDir(), "status_sig")
		relFile := filepath.Join(t.TempDir(), "status_rel")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "connected")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-r6", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("init turn: %v", err)
		}
		return mgr, cb, sess, sigFile, relFile
	}

	waitSignal := func(t *testing.T, path string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for signal file %s", path)
	}

	// 1. Delayed RefreshMCPStatus finishing after NotifyMCPConfigNodesChanged MUST be discarded.
	t.Run("after_notify_config_nodes_changed", func(t *testing.T) {
		mgr, _, sess, sigFile, relFile := setupGatedClaude(t)
		refreshDone := make(chan error, 1)
		go func() {
			_, err := mgr.RefreshMCPStatus(ctx, sess.ID)
			refreshDone <- err
		}()
		waitSignal(t, sigFile)

		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops"},
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-refreshDone; err != nil {
			t.Fatalf("RefreshMCPStatus: %v", err)
		}
		dev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !ok || dev.Status != MCPStatusNeedsReload || len(dev.Tools) != 0 {
			t.Fatalf("stale RefreshMCPStatus overwrote NotifyMCPConfigNodesChanged: %+v", dev)
		}
	})

	// 2. Delayed RefreshMCPStatus finishing after ToggleMCP pre-RPC disable mark MUST be discarded.
	t.Run("after_toggle_mcp_disable", func(t *testing.T) {
		mgr, _, sess, sigFile, relFile := setupGatedClaude(t)
		refreshDone := make(chan error, 1)
		go func() {
			_, err := mgr.RefreshMCPStatus(ctx, sess.ID)
			refreshDone <- err
		}()
		waitSignal(t, sigFile)

		// Start ToggleMCP(disable): marks devops disabled locally before RPC and advances LastRefreshSeq!
		toggleDone := make(chan error, 1)
		go func() {
			_, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false)
			toggleDone <- err
		}()
		// Wait until pre-RPC disable mark is visible.
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if dev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false); ok && dev.DisabledInProject {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// Release the gated mcp_status (both the earlier stale refresh and ToggleMCP's post-toggle query).
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-refreshDone; err != nil {
			t.Fatalf("stale RefreshMCPStatus: %v", err)
		}
		if err := <-toggleDone; err != nil {
			t.Fatalf("ToggleMCP: %v", err)
		}
		dev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !ok || !dev.DisabledInProject || dev.Status != MCPStatusDisabled {
			t.Fatalf("stale RefreshMCPStatus overwrote ToggleMCP disable: %+v", dev)
		}
	})

	// 3. Delayed RefreshMCPStatus finishing after RecordMCPAuthIncident MUST be discarded.
	t.Run("after_record_mcp_auth_incident", func(t *testing.T) {
		mgr, _, sess, sigFile, relFile := setupGatedClaude(t)
		refreshDone := make(chan error, 1)
		go func() {
			_, err := mgr.RefreshMCPStatus(ctx, sess.ID)
			refreshDone <- err
		}()
		waitSignal(t, sigFile)

		mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorForbidden403, "HTTP 403 insufficient_scope", []string{"write:ci"})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-refreshDone; err != nil {
			t.Fatalf("RefreshMCPStatus: %v", err)
		}
		dev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !ok || dev.Status != MCPStatusForbidden || dev.ErrorKind != MCPErrorForbidden403 {
			t.Fatalf("stale RefreshMCPStatus overwrote RecordMCPAuthIncident: %+v", dev)
		}
	})

	// 4. Delayed static RefreshMCPStatus finishing after CompleteMCPAuth (non-fold authorized-pending-reload) MUST be discarded.
	t.Run("after_complete_mcp_auth_non_fold", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"devops":{"type":"http","url":"https://devops.example/mcp"}}}`), 0o600)

		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()
		mgr.mcpHomeDir = home
		cb := &ClaudeCLIBackend{BinaryPath: exe}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-r6-auth", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)
		if _, err := mgr.RefreshMCPStatus(ctx, sess.ID); err != nil {
			t.Fatalf("initial static refresh: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}

		// Pause the next static RefreshMCPStatus inside mcpStaticReadHook, complete auth (cliErr -> auth-failed)
		// while refresh is in flight, then release refresh -> auth-failed MUST NOT be overwritten with pending!
		inHook := make(chan struct{})
		releaseHook := make(chan struct{})
		mgr.mcpStaticReadHook = func() {
			close(inHook)
			<-releaseHook
		}
		refreshDone := make(chan error, 1)
		go func() {
			_, rErr := mgr.RefreshMCPStatus(ctx, sess.ID)
			refreshDone <- rErr
		}()
		<-inHook

		if _, _, cErr := mgr.CompleteMCPAuth(ctx, binding, 1, errors.New("oauth denied")); cErr == nil {
			t.Fatal("expected error from failed CompleteMCPAuth")
		}
		close(releaseHook)
		if err := <-refreshDone; err != nil {
			t.Fatalf("RefreshMCPStatus: %v", err)
		}
		dev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !ok || dev.Status != MCPStatusAuthFailed {
			t.Fatalf("stale RefreshMCPStatus overwrote CompleteMCPAuth auth-failed: %+v", dev)
		}
	})
}

func TestR7EffectiveSourceScopePrecedenceInNotifyMCPConfigNodesChanged(t *testing.T) {
	projA := t.TempDir()
	projB := t.TempDir()
	mgr := NewManager(nil, nil, nil)
	mgr.mcpHomeDir = t.TempDir()

	sA := &Session{ID: "s-proj-a", WorkspaceRoot: projA, BackendID: "claude_cli", BackendKind: BackendClaudeCLI}
	sB := &Session{ID: "s-proj-b", WorkspaceRoot: projB, BackendID: "claude_cli", BackendKind: BackendClaudeCLI}
	mgr.PutSession(sA)
	mgr.PutSession(sB)

	mgr.mu.Lock()
	mgr.mcpRuntime = map[string]*MCPSessionSnapshot{
		sA.ID: {
			SessionID:   sA.ID,
			BackendID:   "claude_cli",
			BackendKind: BackendClaudeCLI,
			Servers: []MCPServerStatus{
				{
					Name:        "shared",
					Scope:       "project",
					ProjectRoot: projA,
					ConfigPath:  filepath.Join(projA, ".mcp.json"),
					Status:      MCPStatusNeedsAuth,
					Tools:       []string{"proj_tool"},
					ConfigRev:   100,
					AuthOp:      &MCPOpBinding{OpSeq: 501, Stage: "browser"},
				},
				{
					Name:        "local-srv",
					Scope:       "local",
					ProjectRoot: projA,
					Status:      MCPStatusNeedsAuth,
					Tools:       []string{"local_tool"},
					ConfigRev:   101,
					AuthOp:      &MCPOpBinding{OpSeq: 502, Stage: "browser"},
				},
				{
					Name:      "unknown-scope",
					Scope:     "",
					Status:    MCPStatusConnected,
					Tools:     []string{"unk_tool"},
					ConfigRev: 102,
					AuthOp:    &MCPOpBinding{OpSeq: 503, Stage: "browser"},
				},
			},
		},
		sB.ID: {
			SessionID:   sB.ID,
			BackendID:   "claude_cli",
			BackendKind: BackendClaudeCLI,
			Servers: []MCPServerStatus{
				{
					Name:      "shared",
					Scope:     "user",
					Status:    MCPStatusConnected,
					Tools:     []string{"user_tool"},
					ConfigRev: 200,
					AuthOp:    &MCPOpBinding{OpSeq: 601, Stage: "browser"},
				},
			},
		},
	}
	mgr.mu.Unlock()

	// 1. User-level edit for "shared" and "local-srv" is SHADOWED on sA (project/local override),
	// so sA's AuthOp & Tools MUST remain untouched, while sB (Scope="user") IS invalidated!
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "user", RawName: "shared", Deleted: false},
		{ClientID: "claude", Scope: "user", RawName: "local-srv", Deleted: false},
	})

	snapA := mgr.MCPSnapshot(sA.ID)
	if sh, ok := findMCPServer(snapA.Servers, "shared", false); !ok || sh.AuthOp == nil || sh.AuthOp.OpSeq != 501 || sh.ConfigRev != 100 || len(sh.Tools) != 1 {
		t.Fatalf("user-level change MUST NOT invalidate project-overridden server: %+v", sh)
	}
	if loc, ok := findMCPServer(snapA.Servers, "local-srv", false); !ok || loc.AuthOp == nil || loc.AuthOp.OpSeq != 502 || loc.ConfigRev != 101 {
		t.Fatalf("user-level change MUST NOT invalidate local-overridden server: %+v", loc)
	}
	snapB := mgr.MCPSnapshot(sB.ID)
	if shB, ok := findMCPServer(snapB.Servers, "shared", false); !ok || shB.AuthOp != nil || shB.ConfigRev == 200 || shB.Status != MCPStatusNeedsReload || len(shB.Tools) != 0 {
		t.Fatalf("user-level change MUST invalidate user-scoped server on sB: %+v", shB)
	}

	// 2. Unknown server scope ("") IS conservatively invalidated on user-level change.
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "user", RawName: "unknown-scope", Deleted: false},
	})
	if unk, ok := findMCPServer(mgr.MCPSnapshot(sA.ID).Servers, "unknown-scope", false); !ok || unk.AuthOp != nil || unk.ConfigRev == 102 || unk.Status != MCPStatusNeedsReload {
		t.Fatalf("unknown-scope server must be conservatively invalidated: %+v", unk)
	}

	// 3. Deleting the project override for projA invalidates "shared" on sA (underlying user server
	// may now become effective), while isolating projB!
	mgr.mu.Lock()
	mgr.mcpRuntime[sB.ID].Servers[0].Status = MCPStatusConnected
	mgr.mcpRuntime[sB.ID].Servers[0].ConfigRev = 250
	mgr.mcpRuntime[sB.ID].Servers[0].AuthOp = &MCPOpBinding{OpSeq: 602, Stage: "browser"}
	mgr.mu.Unlock()

	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "project", ProjectRoot: projA, ConfigPath: filepath.Join(projA, ".mcp.json"), RawName: "shared", Deleted: true},
	})
	snapA = mgr.MCPSnapshot(sA.ID)
	if sh, ok := findMCPServer(snapA.Servers, "shared", false); !ok || sh.AuthOp != nil || sh.ConfigRev == 100 || sh.Status != MCPStatusNeedsReload || len(sh.Tools) != 0 || sh.Scope != "" {
		t.Fatalf("deleting project override MUST invalidate sA shared server and clear stale scope when disk unconfirmed: %+v", sh)
	}
	snapB = mgr.MCPSnapshot(sB.ID)
	if shB, ok := findMCPServer(snapB.Servers, "shared", false); !ok || shB.AuthOp == nil || shB.AuthOp.OpSeq != 602 || shB.ConfigRev != 250 || shB.Status != MCPStatusConnected {
		t.Fatalf("projA project deletion MUST NOT affect projB session: %+v", shB)
	}
}

func TestR8BoundedPipeWriteTimeoutOnWedgedClaudeAndACPPipes(t *testing.T) {
	// 1. Wedged Claude stdin pipe (io.Pipe with NO reader): writeLineCtx MUST return DeadlineExceeded promptly!
	t.Run("claude_wedged_pipe_write_returns_deadline_exceeded", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()

		proc := &claudeSessionProc{
			stdin:     pw,
			stopCh:    make(chan struct{}),
			doneCh:    make(chan struct{}),
			writeGate: make(chan struct{}, 1),
		}
		close(proc.doneCh)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := proc.writeLineCtx(ctx, `{"type":"user","message":{"role":"user","content":"wedged"}}`+"\n")
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on wedged Claude pipe, got %v", err)
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("wedged Claude write took too long to cancel: %v", elapsed)
		}
		if !proc.isStopped() {
			t.Fatal("expected wedged Claude proc to be marked stopped/closed after write timeout")
		}
		// Subsequent write immediately fails without blocking.
		if err2 := proc.writeLineCtx(context.Background(), "second\n"); err2 == nil {
			t.Fatal("expected subsequent write after wedged timeout to fail immediately")
		}
	})

	// 2. Wedged ACP stdin pipe (io.Pipe with NO reader): writeJSONCtx and callWithCancel MUST return DeadlineExceeded promptly!
	t.Run("acp_wedged_pipe_write_and_call_return_deadline_exceeded", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()

		cCtx, cCancel := context.WithCancel(context.Background())
		client := &acpStdioClient{
			stdin:     pw,
			writeGate: make(chan struct{}, 1),
			pending:   make(map[int64]chan acpRPCResult),
			closeCh:   make(chan struct{}),
			doneCh:    make(chan struct{}),
			ctx:       cCtx,
			cancel:    cCancel,
		}
		close(client.doneCh)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := client.call(ctx, "session/prompt", map[string]any{"sessionId": "s1"}, nil)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on wedged ACP pipe, got %v", err)
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("wedged ACP write took too long to cancel: %v", elapsed)
		}
		if !client.isClosed() {
			t.Fatal("expected wedged ACP client to be marked closed after write timeout")
		}
		// Calling close() after wedged write MUST NOT deadlock.
		client.close()
	})

	// 3. Wedged ACP notifyCtx (e.g. session/cancel on wedged pipe) MUST return DeadlineExceeded promptly!
	t.Run("acp_wedged_notify_ctx_returns_deadline_exceeded", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()

		cCtx, cCancel := context.WithCancel(context.Background())
		client := &acpStdioClient{
			stdin:     pw,
			writeGate: make(chan struct{}, 1),
			pending:   make(map[int64]chan acpRPCResult),
			closeCh:   make(chan struct{}),
			doneCh:    make(chan struct{}),
			ctx:       cCtx,
			cancel:    cCancel,
		}
		close(client.doneCh)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := client.notifyCtx(ctx, "session/cancel", map[string]any{"sessionId": "s1"})
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on wedged ACP notifyCtx, got %v", err)
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("wedged ACP notifyCtx took too long to cancel: %v", elapsed)
		}
		client.close()
	})
}

func TestR9ParseClaudeMCPAuthHintTighteningAndEmptySnapshotGodeGuard(t *testing.T) {
	// 1. Business validation words containing "forbidden" or "oauth" MUST NOT trigger auth/403 hints.
	falsePositives := []struct {
		name string
		text string
	}{
		{"forbidden_field_sort", "validation error: forbidden field: sort"},
		{"forbidden_parameter", "invalid request: forbidden parameter 'limit'"},
		{"invalid_oauth_provider", "invalid value for oauth_provider: expected github or gitlab"},
		{"unknown_oauth_client", "unknown oauth_client: acme-prod"},
		{"missing_refresh_token_param", "missing parameter: refresh_token"},
	}
	for _, tc := range falsePositives {
		t.Run("no_false_positive_"+tc.name, func(t *testing.T) {
			if h, ok := ParseClaudeMCPAuthHint("mcp__linear__query", tc.text); ok {
				t.Fatalf("expected NO auth hint for business error %q, got %+v", tc.text, h)
			}
		})
	}

	// 2. Real uncoded auth expiry & explicit authorization failures MUST still classify cleanly.
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__deploy", "OAuth token expired, please re-authenticate"); !ok || h.ServerName != "devops" || h.ErrorKind != MCPErrorOAuthExpired {
		t.Fatalf("expected oauth-expired for uncoded expiry message, got (%+v, %v)", h, ok)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__deploy", "Access denied: missing required scope: write:deploy"); !ok || h.ErrorKind != MCPErrorForbidden403 || !slices.Equal(h.MissingScopes, []string{"write:deploy"}) {
		t.Fatalf("expected forbidden-403 with missing scope for access denied, got (%+v, %v)", h, ok)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__deploy", "HTTP 401 Unauthorized: oauth credentials rejected"); !ok || h.ErrorKind != MCPErrorOAuthExpired {
		t.Fatalf("expected oauth-expired for 401+oauth, got (%+v, %v)", h, ok)
	}

	// 3. Empty-snapshot "gode" guard in CheckMCPActionCapability & ToggleMCP + clean copy (no "执行登录时").
	bareGode := MCPServerStatus{Name: "gode"} // Builtin=false, ReservedConflict=false
	for _, act := range []string{"auth", "reconnect", "toggle-disable", "logout"} {
		if ok, reason := CheckMCPActionCapability(bareGode, BackendClaudeCLI, act); ok || reason == "" {
			t.Fatalf("CheckMCPActionCapability(bare gode, %s) = (%v, %q), want blocked", act, ok, reason)
		}
	}
	if ok, note := CheckMCPActionCapability(MCPServerStatus{Name: "devops"}, BackendClaudeCLI, "toggle-disable"); !ok || strings.Contains(note, "执行登录时") {
		t.Fatalf("toggle-disable must allow with clean note (no copy-pasted login text), got (%v, %q)", ok, note)
	}
	if ok, note := CheckMCPActionCapability(MCPServerStatus{Name: "devops"}, BackendClaudeCLI, "logout"); !ok || strings.Contains(note, "执行登录时") {
		t.Fatalf("logout caveat must not contain copy-pasted '执行登录时', got (%v, %q)", ok, note)
	}

	// End-to-end Manager.ToggleMCP(ctx, sid, "gode", false) on empty snapshot (no prior RefreshMCPStatus) MUST be rejected!
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()
	cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/never-invoked", PersistentStream: true}
	mgr.RegisterBackend(cb)
	mgr.PutSession(&Session{ID: "s-empty-gode", WorkspaceRoot: t.TempDir(), BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent})
	if _, err := mgr.ToggleMCP(context.Background(), "s-empty-gode", "gode", false); err == nil {
		t.Fatal("ToggleMCP on 'gode' with empty snapshot MUST be rejected")
	}
}

func TestR10ClaudeToggleMCPOriginValidationAndStateVerification(t *testing.T) {
	exe := testExecutable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	setupTwoSessions := func(t *testing.T, mode string, extraEnv map[string]string) (*Manager, *ClaudeCLIBackend, *Session, *Session) {
		t.Helper()
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", mode)
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "connected")
		for k, v := range extraEnv {
			t.Setenv(k, v)
		}
		ws := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		mgr.RegisterBackend(&OpenAICompatBackend{})

		s1 := &Session{ID: "s-r10-1", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		s2 := &Session{ID: "s-r10-2", WorkspaceRoot: ws, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(s1)
		mgr.PutSession(s2)
		if err := mgr.SendPromptWait(ctx, s1, cb.ID(), "init1", nil); err != nil {
			t.Fatalf("init s1: %v", err)
		}
		if err := mgr.SendPromptWait(ctx, s2, cb.ID(), "init2", nil); err != nil {
			t.Fatalf("init s2: %v", err)
		}
		return mgr, cb, s1, s2
	}

	// 1. Toggle RPC succeeds, but post-toggle QueryMCPStatus still reports target "connected" ->
	// MUST return error, keep honest reported state (NOT disabled), and NOT broadcast disabled to sibling s2!
	t.Run("target_still_connected_after_disable_errors_without_broadcast", func(t *testing.T) {
		mgr, _, s1, s2 := setupTwoSessions(t, "toggle_stays_connected", nil)
		snap, err := mgr.ToggleMCP(ctx, s1.ID, "devops", false)
		if err == nil {
			t.Fatal("expected error when post-toggle QueryMCPStatus reports devops still connected")
		}
		if dev1, ok := findMCPServer(snap.Servers, "devops", false); !ok || dev1.Status != MCPStatusConnected || dev1.DisabledInProject {
			t.Fatalf("expected s1 devops to honestly reflect connected (not false disabled), got %+v", dev1)
		}
		if snap.LastError == "" {
			t.Fatalf("expected LastError recorded on mismatch: %+v", snap)
		}
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || dev2.DisabledInProject || dev2.Status != MCPStatusConnected {
			t.Fatalf("sibling s2 MUST NOT receive disabled broadcast on mismatch: %+v", dev2)
		}
	})

	// 2. Toggle RPC succeeds, but post-toggle QueryMCPStatus omits target completely ->
	// MUST return error and NOT broadcast disabled to sibling s2!
	t.Run("target_missing_after_toggle_errors_without_broadcast", func(t *testing.T) {
		mgr, _, s1, s2 := setupTwoSessions(t, "toggle_drops_target", nil)
		snap, err := mgr.ToggleMCP(ctx, s1.ID, "devops", false)
		if err == nil {
			t.Fatal("expected error when post-toggle QueryMCPStatus omits target devops")
		}
		if snap.LastError == "" {
			t.Fatalf("expected LastError populated when target missing: %+v", snap)
		}
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || dev2.DisabledInProject || dev2.Status != MCPStatusConnected {
			t.Fatalf("sibling s2 MUST NOT receive disabled broadcast when target missing: %+v", dev2)
		}
	})

	// 3. Original proc exits during post-toggle QueryMCPStatus -> !originValid ->
	// MUST return ErrStaleMCPOpBinding and NOT broadcast to sibling s2!
	t.Run("orig_proc_exits_during_post_toggle_query_returns_stale_without_broadcast", func(t *testing.T) {
		mgr, _, s1, s2 := setupTwoSessions(t, "crash_on_status_after_toggle", nil)
		_, err := mgr.ToggleMCP(ctx, s1.ID, "devops", false)
		if !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding when proc exits during post-toggle query, got %v", err)
		}
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || dev2.DisabledInProject || dev2.Status != MCPStatusConnected {
			t.Fatalf("sibling s2 MUST NOT receive disabled broadcast when origin proc exited: %+v", dev2)
		}
	})

	// 4. Backend switched mid-toggle -> !originValid ->
	// MUST return ErrStaleMCPOpBinding and NOT broadcast to sibling s2!
	t.Run("backend_switched_mid_toggle_returns_stale_without_broadcast", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "toggle_sig")
		relFile := filepath.Join(t.TempDir(), "toggle_rel")
		mgr, _, s1, s2 := setupTwoSessions(t, "slow_toggle", map[string]string{
			"FAKE_CLAUDE_TOGGLE_SIGNAL":  sigFile,
			"FAKE_CLAUDE_TOGGLE_RELEASE": relFile,
		})
		done := make(chan error, 1)
		go func() {
			_, err := mgr.ToggleMCP(ctx, s1.ID, "devops", false)
			done <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for slow_toggle to start")
		}
		mgr.UpdateSession(s1.ID, func(s *Session) {
			s.BackendID = "openai"
			s.BackendKind = BackendOpenAICompat
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-done; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("expected ErrStaleMCPOpBinding after backend switch mid-toggle, got %v", err)
		}
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || dev2.DisabledInProject || dev2.Status != MCPStatusConnected {
			t.Fatalf("sibling s2 MUST NOT receive disabled broadcast after origin backend switch: %+v", dev2)
		}
	})
}

func TestF4FirstRefreshAndReconnectRequeryBlockedByConcurrentConfigChange(t *testing.T) {
	// 1. First-ever RefreshMCPStatus (no existing snapshot yet!) interleaved with NotifyMCPConfigNodesChanged:
	//    stale first refresh MUST NOT backfill old server list as the initial snapshot.
	t.Run("first_refresh_before_any_snapshot_blocked_by_config_change", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		claudePath := filepath.Join(home, ".claude.json")
		if err := os.WriteFile(claudePath, []byte(`{"mcpServers":{"old-srv":{"type":"http","url":"https://old.example.com/mcp"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(nil, nil, nil)
		mgr.mcpHomeDir = home
		cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/claude", PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "f4-first-refresh", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
		mgr.PutSession(sess)

		entered := make(chan struct{})
		release := make(chan struct{})
		mgr.mcpStaticReadHook = func() {
			close(entered)
			<-release
		}

		done := make(chan error, 1)
		go func() {
			_, err := mgr.RefreshMCPStatus(context.Background(), sess.ID)
			done <- err
		}()
		<-entered

		// Confirm there is still NO snapshot yet, then fire config change notification!
		mgr.mu.RLock()
		hadSnap := mgr.mcpRuntime[sess.ID] != nil
		mgr.mu.RUnlock()
		if hadSnap {
			t.Fatalf("expected no snapshot yet before first refresh completes")
		}
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", ConfigPath: claudePath, RawName: "old-srv", Deleted: true},
		})
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first RefreshMCPStatus returned err: %v", err)
		}
		if srv, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "old-srv", false); ok {
			t.Fatalf("F4 violation: stale first refresh backfilled old-srv despite concurrent config change: %+v", srv)
		}
		// Verify DeleteSession cleans up mcpSessionInvalidSeq to avoid unbounded growth.
		_ = mgr.DeleteSession(proj, sess.ID)
		mgr.mu.RLock()
		_, stillTracked := mgr.mcpSessionInvalidSeq[sess.ID]
		mgr.mu.RUnlock()
		if stillTracked {
			t.Fatalf("DeleteSession did not clean up mcpSessionInvalidSeq for %q", sess.ID)
		}
	})

	// 2. Live Claude ReconnectMCP post-reconnect QueryMCPStatus interleaved with config change:
	//    stale QueryMCPStatus MUST return ErrStaleMCPOpBinding and NEVER overwrite NeedsReload / empty tools.
	t.Run("reconnect_requery_blocked_by_midflight_config_change", func(t *testing.T) {
		exe := testExecutable(t)
		sigFile := filepath.Join(t.TempDir(), "f4_rec_sig")
		relFile := filepath.Join(t.TempDir(), "f4_rec_rel")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "connected")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

		proj := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "f4-rec-sess", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn failed: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, _, err := mgr.ReconnectMCP(ctx, sess.ID, "devops")
			errCh <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatalf("timed out waiting for ReconnectMCP QueryMCPStatus (errCh len=%d)", len(errCh))
		}

		// Config changes mid-flight while QueryMCPStatus is paused!
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)

		if err := <-errCh; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("F4 violation: expected ErrStaleMCPOpBinding when config changed during ReconnectMCP requery, got %v", err)
		}
		dev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !ok || dev.Status != MCPStatusNeedsReload || len(dev.Tools) != 0 {
			t.Fatalf("F4 violation: stale ReconnectMCP QueryMCPStatus overwrote NeedsReload/empty tools: %+v", dev)
		}
	})

	// 3. Live Claude ToggleMCP post-toggle QueryMCPStatus interleaved with config change:
	//    stale QueryMCPStatus MUST return ErrStaleMCPOpBinding and NOT broadcast to sibling sessions.
	t.Run("toggle_requery_blocked_by_midflight_config_change", func(t *testing.T) {
		exe := testExecutable(t)
		sigFile := filepath.Join(t.TempDir(), "f4_tog_sig")
		relFile := filepath.Join(t.TempDir(), "f4_tog_rel")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "disabled")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

		proj := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		s1 := &Session{ID: "f4-tog-1", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		s2 := &Session{ID: "f4-tog-2", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(s1)
		mgr.PutSession(s2)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, s1, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn s1: %v", err)
		}
		mgr.mu.Lock()
		mgr.mcpRuntime[s2.ID] = &MCPSessionSnapshot{
			SessionID:   s2.ID,
			BackendID:   cb.ID(),
			BackendKind: BackendClaudeCLI,
			Servers: []MCPServerStatus{
				{Name: "devops", Scope: "user", Status: MCPStatusConnected, ConfigRev: 55},
			},
		}
		mgr.mu.Unlock()

		errCh := make(chan error, 1)
		go func() {
			_, err := mgr.ToggleMCP(ctx, s1.ID, "devops", false)
			errCh <- err
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for ToggleMCP QueryMCPStatus")
		}

		// Config changes mid-flight while post-toggle QueryMCPStatus is paused!
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		_ = os.WriteFile(relFile, []byte("go"), 0o600)

		if err := <-errCh; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("F4 violation: expected ErrStaleMCPOpBinding when config changed during ToggleMCP requery, got %v", err)
		}
		// s2 was notified of config change (NeedsReload) and MUST NOT receive stale disabled broadcast!
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || dev2.DisabledInProject {
			t.Fatalf("F4 violation: stale ToggleMCP broadcast disabled to sibling s2: %+v", dev2)
		}
	})
}

func TestF5DeletedProjectOverrideResolvesUserFallbackAndRemovesWhenNone(t *testing.T) {
	home := t.TempDir()
	projA := t.TempDir()
	projB := t.TempDir()

	claudePath := filepath.Join(home, ".claude.json")
	projAMCP := filepath.Join(projA, ".mcp.json")
	projBMCP := filepath.Join(projB, ".mcp.json")

	if err := os.WriteFile(claudePath, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://user-shared.example.com/mcp" }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projAMCP, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://proj-a-shared.example.com/mcp" },
    "proj-only": { "type": "http", "url": "https://proj-a-only.example.com/mcp" }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projBMCP, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://proj-b-shared.example.com/mcp" }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(nil, nil, nil)
	mgr.mcpHomeDir = home
	cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/claude", PersistentStream: true}
	mgr.RegisterBackend(cb)
	sA := &Session{ID: "f5-a", WorkspaceRoot: projA, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
	sB := &Session{ID: "f5-b", WorkspaceRoot: projB, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
	mgr.PutSession(sA)
	mgr.PutSession(sB)

	if _, err := mgr.RefreshMCPStatus(context.Background(), sA.ID); err != nil {
		t.Fatalf("refresh sA: %v", err)
	}
	if _, err := mgr.RefreshMCPStatus(context.Background(), sB.ID); err != nil {
		t.Fatalf("refresh sB: %v", err)
	}
	shA0, ok := findMCPServer(mgr.MCPSnapshot(sA.ID).Servers, "shared", false)
	if !ok || shA0.Scope != "project" {
		t.Fatalf("expected sA shared at project scope initially, got %+v", shA0)
	}
	shB0, ok := findMCPServer(mgr.MCPSnapshot(sB.ID).Servers, "shared", false)
	if !ok || shB0.Scope != "project" {
		t.Fatalf("expected sB shared at project scope initially, got %+v", shB0)
	}

	// 1. Delete project override for "shared" in projA (leaving "proj-only" intact) ->
	//    sA must resolve effective disk source to user scope WITHOUT claiming connected, while sB stays untouched!
	if err := os.WriteFile(projAMCP, []byte(`{
  "mcpServers": {
    "proj-only": { "type": "http", "url": "https://proj-a-only.example.com/mcp" }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "project", ProjectRoot: projA, ConfigPath: projAMCP, RawName: "shared", Deleted: true},
	})
	shA1, ok := findMCPServer(mgr.MCPSnapshot(sA.ID).Servers, "shared", false)
	if !ok || shA1.Scope != "user" || cleanPathForCompare(shA1.ConfigPath) != cleanPathForCompare(claudePath) || shA1.ProjectRoot != "" || shA1.Status != MCPStatusNeedsReload || len(shA1.Tools) != 0 {
		t.Fatalf("F5 violation: deleting project override must resolve user fallback with NeedsReload (never connected): %+v", shA1)
	}
	shB1, ok := findMCPServer(mgr.MCPSnapshot(sB.ID).Servers, "shared", false)
	if !ok || shB1.Scope != "project" || shB1.ConfigRev != shB0.ConfigRev {
		t.Fatalf("F5 violation: projA deletion must not affect projB: %+v", shB1)
	}

	// 2. Subsequent user-level edit BEFORE any refresh MUST now be visible on sA (no longer shadowed!),
	//    while STILL shadowed on sB!
	revBeforeUserEdit := shA1.ConfigRev
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "user", ConfigPath: claudePath, RawName: "shared", Deleted: false},
	})
	shA2, ok := findMCPServer(mgr.MCPSnapshot(sA.ID).Servers, "shared", false)
	if !ok || shA2.ConfigRev == revBeforeUserEdit {
		t.Fatalf("F5 violation: subsequent user edit after project removal was still shadowed on sA: %+v", shA2)
	}
	shB2, ok := findMCPServer(mgr.MCPSnapshot(sB.ID).Servers, "shared", false)
	if !ok || shB2.ConfigRev != shB0.ConfigRev {
		t.Fatalf("user edit must remain shadowed on projB: %+v", shB2)
	}

	// 3. Delete project-only server ("proj-only") with NO user fallback -> removed cleanly from sA!
	if err := os.WriteFile(projAMCP, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "claude", Scope: "project", ProjectRoot: projA, ConfigPath: projAMCP, RawName: "proj-only", Deleted: true},
	})
	if po, ok := findMCPServer(mgr.MCPSnapshot(sA.ID).Servers, "proj-only", false); ok {
		t.Fatalf("F5 violation: deleted server with no fallback on disk should be removed when inactive: %+v", po)
	}
}

func TestF6ClaudeApprovalReplyBlockedPipeUnblocksOnCancelAndRecovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX pipe test")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-claude-approval-wedged")
	// On first run (marker absent), emits can_use_tool control_request and then sleeps without
	// reading stdin again; on second run (marker present), completes a normal turn immediately.
	marker := filepath.Join(dir, "second_run")
	script := `#!/bin/sh
if [ -f "$F6_SECOND_MARKER" ]; then
  IFS= read -r prompt
  printf '%s\n' '{"type":"system","subtype":"init","session_id":"cli-f6-fresh"}'
  printf '%s\n' '{"type":"result","session_id":"cli-f6-fresh","is_error":false,"stop_reason":"end_turn"}'
  exit 0
fi
touch "$F6_SECOND_MARKER"
IFS= read -r prompt
printf '%s\n' '{"type":"system","subtype":"init","session_id":"cli-f6-wedged"}'
printf '%s\n' '{"type":"control_request","request_id":"r-f6","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"t-f6","input":{"command":"echo hi","description":"wedged test"}}}'
exec sleep 30
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("F6_SECOND_MARKER", marker)

	broker := NewApprovalBroker(nil)
	b := &ClaudeCLIBackend{BinaryPath: bin, Broker: broker, PersistentStream: true}
	t.Cleanup(func() { b.CloseSession("s-f6") })

	turnCtx, turnCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer turnCancel()
	var evMu sync.Mutex
	var gotCancelledDone bool
	done1 := make(chan error, 1)
	go func() {
		done1 <- b.RunTurn(turnCtx, TurnRequest{
			PrimaryRoot: dir,
			SessionID:   "s-f6",
			Prompt:      "first",
			Mode:        ModeAgent,
			Approval:    ApprovalReview,
		}, func(ev Event) {
			if ev.Kind == EventDone && ev.StopReason == "cancelled" {
				evMu.Lock()
				gotCancelledDone = true
				evMu.Unlock()
			}
		})
	}()

	p := pendingCommand(t, broker, "s-f6")

	// Replace proc.stdin with a guaranteed-blocking pipe writer whose read end is never drained,
	// proving permissions.reply honors turnCtx cancellation rather than hanging forever on writeLine!
	b.mu.Lock()
	wedgedProc := b.procs["s-f6"]
	b.mu.Unlock()
	if wedgedProc == nil {
		t.Fatalf("expected active persistent claude proc")
	}
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	wedgedProc.stdinMu.Lock()
	origStdin := wedgedProc.stdin
	wedgedProc.stdin = pw
	wedgedProc.stdinMu.Unlock()
	if origStdin != nil {
		_ = origStdin.Close()
	}

	// Approve the command so runPersistentTurn enters permissions.reply -> blocked writeLineCtx!
	broker.ResolveRequest("s-f6", p.ID, DecisionAllowOnce)
	time.Sleep(40 * time.Millisecond)

	startCancel := time.Now()
	turnCancel()
	select {
	case err := <-done1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from blocked approval reply, got %v", err)
		}
		if elapsed := time.Since(startCancel); elapsed > 1500*time.Millisecond {
			t.Fatalf("F6 violation: blocked approval reply took %v to cancel", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("F6 violation: RunTurn hung indefinitely in permissions.reply on blocked stdin pipe")
	}
	evMu.Lock()
	cancelledEv := gotCancelledDone
	evMu.Unlock()
	if !cancelledEv {
		t.Fatalf("F6 violation: expected EventDone{StopReason: cancelled} on blocked approval reply cancel")
	}

	// Verify old wedged proc was dropped and is NOT reused on the next turn!
	b.mu.Lock()
	remaining := b.procs["s-f6"]
	b.mu.Unlock()
	if remaining == wedgedProc {
		t.Fatalf("F6 violation: wedged proc must be dropped after blocked approval reply")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := b.RunTurn(ctx2, TurnRequest{
		PrimaryRoot: dir,
		SessionID:   "s-f6",
		Prompt:      "second",
		Mode:        ModeAgent,
		Approval:    ApprovalReview,
	}, func(Event) {}); err != nil {
		t.Fatalf("next turn after blocked approval reply recovery failed: %v", err)
	}
}

func TestF7AuthHintHTTP401PrecedenceAndOSPermissionExclusion(t *testing.T) {
	// 1. Local OS/filesystem permission errors MUST NOT be misclassified as MCP 403!
	for _, osErr := range []string{
		"open report.csv: permission denied",
		"stat /etc/shadow: permission denied",
		"mkdir /var/protected: EACCES permission denied",
		"open /root/secret.txt: access denied (EACCES)",
		"unlink /tmp/locked: operation not permitted",
	} {
		if h, ok := ParseClaudeMCPAuthHint("mcp__files__read_file", osErr); ok {
			t.Fatalf("F7 violation: local OS permission error %q misclassified as %+v", osErr, h)
		}
	}

	// 2. Explicit HTTP 401 with trailing "access denied" MUST keep 401/OAuth/static-header classification,
	//    NEVER downgraded to 403!
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__list", "HTTP 401 Unauthorized: OAuth token expired, access denied"); !ok || h.ErrorKind != MCPErrorOAuthExpired {
		t.Fatalf("F7 violation: HTTP 401 OAuth expired with 'access denied' got (%+v, %v), want %q", h, ok, MCPErrorOAuthExpired)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__billing__list", "HTTP 401 Unauthorized: invalid X-API-Key, access denied"); !ok || h.ErrorKind != MCPErrorStaticHeader401 {
		t.Fatalf("F7 violation: HTTP 401 static-header with 'access denied' got (%+v, %v), want %q", h, ok, MCPErrorStaticHeader401)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__opaque__ping", "HTTP 401 Unauthorized: access denied"); ok {
		t.Fatalf("F7 violation: bare HTTP 401 with 'access denied' must NOT be downgraded to 403 or OAuth, got %+v", h)
	}

	// 3. Real HTTP 403 and uncoded scope/service authorization denials still classify as 403!
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__deploy", "Access denied: missing required scope: write:deploy"); !ok || h.ErrorKind != MCPErrorForbidden403 || !slices.Equal(h.MissingScopes, []string{"write:deploy"}) {
		t.Fatalf("expected forbidden-403 with write:deploy scope, got (%+v, %v)", h, ok)
	}
	if h, ok := ParseClaudeMCPAuthHint("mcp__devops__deploy", "HTTP 403 Forbidden: access denied"); !ok || h.ErrorKind != MCPErrorForbidden403 {
		t.Fatalf("expected forbidden-403 for explicit HTTP 403, got (%+v, %v)", h, ok)
	}
}

// TestG1NotifyDeleteNoRecursiveRLockDeadlockWithQueuedWriter verifies G1:
// NotifyMCPConfigNodesChanged MUST NOT acquire a recursive RLock on m.mu while
// collecting Phase 0 scan parameters, so a writer queued on m.mu.Lock() NEVER deadlocks.
func TestG1NotifyDeleteNoRecursiveRLockDeadlockWithQueuedWriter(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	claudePath := filepath.Join(home, ".claude.json")
	projMCP := filepath.Join(proj, ".mcp.json")

	if err := os.WriteFile(claudePath, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://user-shared.example.com/mcp" },
    "other":  { "type": "http", "url": "https://user-other.example.com/mcp" }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projMCP, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://proj-shared.example.com/mcp" }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(nil, nil, nil)
	mgr.mcpHomeDir = home
	cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/claude", PersistentStream: true}
	mgr.RegisterBackend(cb)
	sess := &Session{ID: "g1-sess", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
	mgr.PutSession(sess)

	if _, err := mgr.RefreshMCPStatus(context.Background(), sess.ID); err != nil {
		t.Fatalf("initial RefreshMCPStatus: %v", err)
	}
	if err := os.WriteFile(projMCP, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	writerDone := make(chan struct{})
	mgr.mcpNotifyPhase0Hook = func() {
		// While NotifyMCPConfigNodesChanged holds its outer m.mu.RLock(), queue a
		// concurrent writer calling m.mu.Lock(). If Phase 0 attempted a second RLock
		// (e.g. calling m.mcpHomePath()), Go's writer-priority RWMutex would deadlock!
		writerStarted := make(chan struct{})
		go func() {
			close(writerStarted)
			mgr.RecordMCPAuthIncident(sess.ID, "other", MCPErrorOAuthExpired, "token expired", nil)
			close(writerDone)
		}()
		<-writerStarted
		time.Sleep(40 * time.Millisecond)
	}

	notifyDone := make(chan struct{})
	go func() {
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "project", ProjectRoot: proj, ConfigPath: projMCP, RawName: "shared", Deleted: true},
		})
		close(notifyDone)
	}()

	select {
	case <-notifyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("G1 violation: NotifyMCPConfigNodesChanged deadlocked under queued writer on m.mu")
	}
	select {
	case <-writerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("G1 violation: queued writer did not complete after NotifyMCPConfigNodesChanged")
	}

	snap := mgr.MCPSnapshot(sess.ID)
	sh, ok := findMCPServer(snap.Servers, "shared", false)
	if !ok || sh.Scope != "user" || sh.Status != MCPStatusNeedsReload {
		t.Fatalf("expected shared resolved to user fallback with NeedsReload, got %+v", sh)
	}
	oth, ok := findMCPServer(snap.Servers, "other", false)
	if !ok || oth.ErrorKind != MCPErrorOAuthExpired {
		t.Fatalf("expected queued writer incident applied on other, got %+v", oth)
	}
}

// TestG4NewerRefreshConfirmedDisableNotRolledBackByLateToggleRequery verifies G4:
// When a newer RefreshMCPStatus already confirms disabled (same ConfigRev, newer LastRefreshSeq),
// a late-arriving ToggleMCP post-toggle requery MUST NOT roll back the server to old connected/tools!
func TestG4NewerRefreshConfirmedDisableNotRolledBackByLateToggleRequery(t *testing.T) {
	exe := testExecutable(t)
	sigFile := filepath.Join(t.TempDir(), "g4_sig")
	relFile := filepath.Join(t.TempDir(), "g4_rel")
	t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
	t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
	t.Setenv("FAKE_CLAUDE_GATE_ONLY_FIRST", "1")
	t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "connected")
	t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
	t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

	proj := t.TempDir()
	projOther := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	mgr.mcpHomeDir = t.TempDir()
	t.Cleanup(mgr.Close)
	cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
	mgr.RegisterBackend(cb)
	sess := &Session{ID: "g4-sess", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	sessSameProj := &Session{ID: "g4-sess-s2", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	sessOtherProj := &Session{ID: "g4-sess-s3", WorkspaceRoot: projOther, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	mgr.PutSession(sess)
	mgr.PutSession(sessSameProj)
	mgr.PutSession(sessOtherProj)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	// Seed s2 (same project, with an active AuthOp!) and s3 (different project).
	mgr.mu.Lock()
	mgr.mcpRuntime[sessSameProj.ID] = &MCPSessionSnapshot{
		SessionID:   sessSameProj.ID,
		BackendID:   cb.ID(),
		BackendKind: BackendClaudeCLI,
		Servers: []MCPServerStatus{
			{Name: "devops", Scope: "user", Status: MCPStatusNeedsAuth, ConfigRev: 41, AuthOp: &MCPOpBinding{OpSeq: 99, SessionID: sessSameProj.ID, BackendID: cb.ID(), ConfigRev: 41}},
		},
	}
	mgr.mcpRuntime[sessOtherProj.ID] = &MCPSessionSnapshot{
		SessionID:   sessOtherProj.ID,
		BackendID:   cb.ID(),
		BackendKind: BackendClaudeCLI,
		Servers: []MCPServerStatus{
			{Name: "devops", Scope: "user", Status: MCPStatusConnected, ConfigRev: 42, Tools: []string{"list_pipelines"}},
		},
	}
	mgr.mu.Unlock()
	beforeDev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
	if !ok || beforeDev.Status != MCPStatusConnected || len(beforeDev.Tools) == 0 {
		t.Fatalf("expected devops initially connected with tools, got %+v", beforeDev)
	}

	// 1. Start ToggleMCP(false) -> optimistic pre-disable runs, CLI toggles disabled,
	//    and ToggleMCP's post-toggle QueryMCPStatus blocks on relFile.
	toggleDone := make(chan error, 1)
	go func() {
		_, err := mgr.ToggleMCP(ctx, sess.ID, "devops", false)
		toggleDone <- err
	}()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sigFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(sigFile); err != nil {
		t.Fatal("timed out waiting for ToggleMCP post-toggle QueryMCPStatus to pause")
	}

	// Capture ConfigRev set by optimistic pre-disable.
	preRevDev, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
	if preRevDev.Status != MCPStatusDisabled || !preRevDev.DisabledInProject {
		t.Fatalf("expected optimistic disabled while toggle in flight, got %+v", preRevDev)
	}

	// 2. A NEWER RefreshMCPStatus runs straight through (FAKE_CLAUDE_GATE_ONLY_FIRST=1)
	//    and confirms devops=disabled with the SAME ConfigRev but a NEWER LastRefreshSeq!
	refSnap, err := mgr.RefreshMCPStatus(ctx, sess.ID)
	if err != nil {
		t.Fatalf("concurrent newer RefreshMCPStatus: %v", err)
	}
	refDev, ok := findMCPServer(refSnap.Servers, "devops", false)
	if !ok || refDev.Status != MCPStatusDisabled || !refDev.DisabledInProject || refDev.ConfigRev != preRevDev.ConfigRev {
		t.Fatalf("expected newer refresh to confirm disabled keeping ConfigRev %d, got %+v", preRevDev.ConfigRev, refDev)
	}

	// 3. Release ToggleMCP's delayed post-toggle QueryMCPStatus ->
	//    MUST succeed cleanly (no false failure), preserve s1 disabled, sync sibling s2
	//    (invalidating s2's AuthOp & rejecting reconnect), and leave other-project s3 untouched (G4, H4)!
	_ = os.WriteFile(relFile, []byte("go"), 0o600)
	if err := <-toggleDone; err != nil {
		t.Fatalf("H4 violation: ToggleMCP confirmed by newer refresh should succeed without false error, got %v", err)
	}
	afterDev, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
	if !ok || afterDev.Status != MCPStatusDisabled || !afterDev.DisabledInProject || len(afterDev.Tools) != 0 {
		t.Fatalf("G4 violation: late ToggleMCP requery rolled back confirmed disabled to %+v", afterDev)
	}
	s2Dev, ok := findMCPServer(mgr.MCPSnapshot(sessSameProj.ID).Servers, "devops", false)
	if !ok || !s2Dev.DisabledInProject || s2Dev.Status != MCPStatusDisabled || s2Dev.AuthOp != nil {
		t.Fatalf("H4 violation: same-project sibling s2 was not synced to disabled with cleared AuthOp: %+v", s2Dev)
	}
	if _, _, recErr := mgr.ReconnectMCP(ctx, sessSameProj.ID, "devops"); recErr == nil {
		t.Fatalf("H4 violation: reconnect on disabled sibling s2 must be rejected")
	}
	s3Dev, ok := findMCPServer(mgr.MCPSnapshot(sessOtherProj.ID).Servers, "devops", false)
	if !ok || s3Dev.DisabledInProject || s3Dev.Status != MCPStatusConnected {
		t.Fatalf("H4 violation: different-project session s3 must stay unaffected: %+v", s3Dev)
	}
}

// TestG5CompleteMCPAuthStep2PreservesSiblingIncidentAndRemovals verifies G5:
// While CompleteMCPAuth Step 2 QueryMCPStatus for server A is in flight:
//   - Sibling B receives a new 403 incident (same ConfigRev, bumped IncidentSeq).
//   - Sibling C is removed from the latest snapshot.
//
// When A's Step 2 completes, ONLY A is updated; B keeps its 403/IncidentSeq/tools and C does NOT reappear!
func TestG5CompleteMCPAuthStep2PreservesSiblingIncidentAndRemovals(t *testing.T) {
	exe := testExecutable(t)
	sigFile := filepath.Join(t.TempDir(), "g5_sig")
	relFile := filepath.Join(t.TempDir(), "g5_rel")
	t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
	t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
	t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
	t.Setenv("FAKE_CLAUDE_EXTRA_SERVERS", "billing,removed-srv")
	t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
	t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

	proj := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	mgr.mcpHomeDir = t.TempDir()
	t.Cleanup(mgr.Close)
	cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
	mgr.RegisterBackend(cb)
	sess := &Session{ID: "g5-sess", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	mgr.PutSession(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
		t.Fatalf("seed turn: %v", err)
	}

	binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth devops: %v", err)
	}

	type compRes struct {
		snap MCPSessionSnapshot
		err  error
	}
	resCh := make(chan compRes, 1)
	go func() {
		snap, _, err := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
		resCh <- compRes{snap: snap, err: err}
	}()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sigFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(sigFile); err != nil {
		t.Fatal("timed out waiting for CompleteMCPAuth Step 2 QueryMCPStatus to pause")
	}

	// Mid-flight during Step 2:
	// (a) Sibling "billing" receives a 403 incident (bumps IncidentSeq, keeps ConfigRev unchanged).
	billBefore, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "billing", false)
	if !ok {
		t.Fatal("expected billing in initial snapshot")
	}
	mgr.RecordMCPAuthIncident(sess.ID, "billing", MCPErrorForbidden403, "HTTP 403 missing scope: billing:write", []string{"billing:write"})
	billAfterInc, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "billing", false)
	if billAfterInc.ConfigRev != billBefore.ConfigRev || billAfterInc.IncidentSeq == 0 || billAfterInc.Status != MCPStatusForbidden {
		t.Fatalf("expected billing 403 incident without ConfigRev bump, got %+v", billAfterInc)
	}

	// (b) Sibling "removed-srv" disappears from the current snapshot (e.g. deleted concurrently).
	mgr.mu.Lock()
	snapLive := mgr.mcpRuntime[sess.ID]
	kept := make([]MCPServerStatus, 0, len(snapLive.Servers))
	for _, sItem := range snapLive.Servers {
		if sItem.Name == "removed-srv" && !sItem.Builtin {
			continue
		}
		kept = append(kept, sItem)
	}
	snapLive.Servers = kept
	mgr.touchMCPSnapshotLocked(snapLive)
	mgr.mu.Unlock()

	// Release Step 2 QueryMCPStatus (returns stale billing=connected + removed-srv=connected + devops=connected).
	_ = os.WriteFile(relFile, []byte("go"), 0o600)
	got := <-resCh
	if got.err != nil {
		t.Fatalf("expected CompleteMCPAuth for devops to succeed, got err=%v", got.err)
	}

	finalSnap := mgr.MCPSnapshot(sess.ID)
	devFinal, ok := findMCPServer(finalSnap.Servers, "devops", false)
	if !ok || devFinal.Status != MCPStatusConnected || devFinal.AuthOp != nil {
		t.Fatalf("expected devops connected with cleared AuthOp, got %+v", devFinal)
	}
	billFinal, ok := findMCPServer(finalSnap.Servers, "billing", false)
	if !ok || billFinal.Status != MCPStatusForbidden || billFinal.ErrorKind != MCPErrorForbidden403 ||
		billFinal.IncidentSeq != billAfterInc.IncidentSeq || !slices.Equal(billFinal.MissingScopes, []string{"billing:write"}) {
		t.Fatalf("G5 violation: Step 2 overwrote sibling billing 403 incident: %+v", billFinal)
	}
	if remFinal, exists := findMCPServer(finalSnap.Servers, "removed-srv", false); exists {
		t.Fatalf("G5 violation: Step 2 resurrected deleted sibling removed-srv: %+v", remFinal)
	}
}

// TestG6FallbackMetadataReplacementAndDefaultHomeResolution verifies G6:
//   - Deleting a project static-header override falling back to plain HTTP user scope clears
//     AuthMode back to "" so OAuth recovery is unblocked and OAuth errors aren't misclassified.
//   - Deleting a project STDIO override with entry-level disabled falls back cleanly to HTTP
//     user scope without retaining stdio/none/entry-disabled, while preserving project-level
//     disabledMcpServers policy.
//   - Production default (m.mcpHomeDir == "") with ONLY ~/.claude.json (no .mcp.json on disk)
//     still resolves os.UserHomeDir() consistently and performs user-scope fallback.
func TestG6FallbackMetadataReplacementAndDefaultHomeResolution(t *testing.T) {
	t.Run("static_header_project_to_plain_http_user_clears_auth_mode", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		claudePath := filepath.Join(home, ".claude.json")
		projMCP := filepath.Join(proj, ".mcp.json")

		if err := os.WriteFile(claudePath, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://user-oauth.example.com/mcp" }
  }
}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(projMCP, []byte(`{
  "mcpServers": {
    "shared": {
      "type": "http",
      "url": "https://proj-header.example.com/mcp",
      "headers": { "Authorization": "Bearer ${API_TOKEN}" }
    }
  }
}`), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(nil, nil, nil)
		mgr.mcpHomeDir = home
		cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/claude", PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "g6-hdr", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
		mgr.PutSession(sess)

		if _, err := mgr.RefreshMCPStatus(context.Background(), sess.ID); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		before, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "shared", false)
		if before.Scope != "project" || before.AuthMode != MCPAuthHeader {
			t.Fatalf("expected project header server initially, got %+v", before)
		}

		if err := os.Remove(projMCP); err != nil {
			t.Fatal(err)
		}
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "project", ProjectRoot: proj, ConfigPath: projMCP, RawName: "shared", Deleted: true},
		})
		after, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "shared", false)
		if !ok || after.Scope != "user" || after.AuthMode != "" || after.Status != MCPStatusNeedsReload {
			t.Fatalf("G6 violation: fallback must clear stale header AuthMode back to empty: %+v", after)
		}
		if okAuth, reason := CheckMCPActionCapability(after, BackendClaudeCLI, "auth"); !okAuth {
			t.Fatalf("G6 violation: auth capability should be unblocked after fallback, got reason=%q", reason)
		}
		mgr.RecordMCPAuthIncident(sess.ID, "shared", MCPErrorOAuthExpired, "OAuth token expired", nil)
		afterInc, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "shared", false)
		if afterInc.ErrorKind != MCPErrorOAuthExpired {
			t.Fatalf("G6 violation: OAuth incident downgraded to %q due to stale AuthMode", afterInc.ErrorKind)
		}
	})

	t.Run("stdio_entry_disabled_to_http_user_and_project_policy_preserved", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		claudePath := filepath.Join(home, ".claude.json")
		projMCP := filepath.Join(proj, ".mcp.json")

		projKeyJSON, _ := json.Marshal(proj)
		if err := os.WriteFile(claudePath, []byte(`{
  "mcpServers": {
    "srv-entry-dis": { "type": "http", "url": "https://user-enabled.example.com/mcp" },
    "srv-proj-pol":  { "type": "http", "url": "https://user-pol.example.com/mcp" }
  },
  "projects": {
    `+string(projKeyJSON)+`: {
      "disabledMcpServers": ["srv-proj-pol"]
    }
  }
}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(projMCP, []byte(`{
  "mcpServers": {
    "srv-entry-dis": { "command": "npx", "args": ["mcp-tool"], "disabled": true },
    "srv-proj-pol":  { "command": "npx", "args": ["mcp-pol"] }
  }
}`), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(nil, nil, nil)
		mgr.mcpHomeDir = home
		cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/claude", PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "g6-stdio", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
		mgr.PutSession(sess)

		if _, err := mgr.RefreshMCPStatus(context.Background(), sess.ID); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		if err := os.Remove(projMCP); err != nil {
			t.Fatal(err)
		}
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "project", ProjectRoot: proj, ConfigPath: projMCP, RawName: "srv-entry-dis", Deleted: true},
			{ClientID: "claude", Scope: "project", ProjectRoot: proj, ConfigPath: projMCP, RawName: "srv-proj-pol", Deleted: true},
		})

		entryDis, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "srv-entry-dis", false)
		if !ok || entryDis.Scope != "user" || entryDis.Transport != "http" || entryDis.AuthMode != "" ||
			entryDis.DisabledInProject || entryDis.Status != MCPStatusNeedsReload {
			t.Fatalf("G6 violation: STDIO entry-disabled fallback retained stale fields: %+v", entryDis)
		}
		projPol, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "srv-proj-pol", false)
		if !ok || projPol.Scope != "user" || projPol.Transport != "http" || projPol.AuthMode != "" ||
			!projPol.DisabledInProject || projPol.Status != MCPStatusDisabled {
			t.Fatalf("G6 violation: project-level disabledMcpServers policy must stay preserved on fallback: %+v", projPol)
		}
	})

	t.Run("user_only_config_resolves_default_home_when_manager_override_empty", func(t *testing.T) {
		tmpHome := t.TempDir()
		proj := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("USERPROFILE", tmpHome)

		claudePath := filepath.Join(tmpHome, ".claude.json")
		if err := os.WriteFile(claudePath, []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://default-home-user.example.com/mcp" }
  }
}`), 0o600); err != nil {
			t.Fatal(err)
		}
		// Notice: NO <proj>/.mcp.json exists on disk (already removed before notification),
		// AND mgr.mcpHomeDir is intentionally left "" (exact production default)!
		mgr := NewManager(nil, nil, nil)
		cb := &ClaudeCLIBackend{BinaryPath: "/nonexistent/claude", PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "g6-defhome", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI}
		mgr.PutSession(sess)

		projMCP := filepath.Join(proj, ".mcp.json")
		mgr.mu.Lock()
		mgr.mcpRuntime[sess.ID] = &MCPSessionSnapshot{
			SessionID:   sess.ID,
			BackendID:   cb.ID(),
			BackendKind: BackendClaudeCLI,
			Servers: []MCPServerStatus{
				{
					Name:        "shared",
					Scope:       "project",
					ConfigPath:  projMCP,
					ProjectRoot: proj,
					Transport:   "http",
					AuthMode:    MCPAuthHeader,
					Status:      MCPStatusConnected,
					ConfigRev:   7,
				},
			},
		}
		mgr.mu.Unlock()

		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "project", ProjectRoot: proj, ConfigPath: projMCP, RawName: "shared", Deleted: true},
		})
		after, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "shared", false)
		if !ok || after.Scope != "user" || cleanPathForCompare(after.ConfigPath) != cleanPathForCompare(claudePath) ||
			after.AuthMode != "" || after.Status != MCPStatusNeedsReload {
			t.Fatalf("G6 violation: empty mgr.mcpHomeDir with user-only ~/.claude.json failed to resolve fallback: %+v", after)
		}
	})
}

// TestH5CompleteMCPAuthStep2TargetRequeryPreservesSiblingsAndHandlesSecondIncident verifies H5:
//   - When BOTH siblings (billing 403 + removed-srv deletion) AND target (devops OAuth incident)
//     mutate during Step 2's first query, triggering a second QueryMCPStatus MUST still preserve
//     all sibling incidents & removals (never re-entering full-list fold).
//   - When target receives a NEW 403 incident during the second re-query itself, Step 2 MUST NOT
//     overwrite that 403 with the stale connected response and MUST return an unconfirmed error.
func TestH5CompleteMCPAuthStep2TargetRequeryPreservesSiblingsAndHandlesSecondIncident(t *testing.T) {
	exe := testExecutable(t)

	t.Run("target_and_siblings_mutated_during_first_query_preserves_siblings", func(t *testing.T) {
		sigFile := filepath.Join(t.TempDir(), "h5_1_sig")
		relFile := filepath.Join(t.TempDir(), "h5_1_rel")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_GATE_ONLY_FIRST", "1")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
		t.Setenv("FAKE_CLAUDE_EXTRA_SERVERS", "billing,removed-srv")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

		proj := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "h5-s1", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, _, cErr := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			errCh <- cErr
		}()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for Step 2 first QueryMCPStatus")
		}

		// Mutate billing (403), remove removed-srv, AND record a new incident on target devops!
		mgr.RecordMCPAuthIncident(sess.ID, "billing", MCPErrorForbidden403, "HTTP 403 missing scope: billing:write", []string{"billing:write"})
		billInc, _ := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "billing", false)
		mgr.mu.Lock()
		snapLive := mgr.mcpRuntime[sess.ID]
		kept := make([]MCPServerStatus, 0, len(snapLive.Servers))
		for _, sItem := range snapLive.Servers {
			if sItem.Name == "removed-srv" && !sItem.Builtin {
				continue
			}
			kept = append(kept, sItem)
		}
		snapLive.Servers = kept
		mgr.touchMCPSnapshotLocked(snapLive)
		mgr.mu.Unlock()
		mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorOAuthExpired, "OAuth token expired mid-verify", nil)

		// Release query #1 -> triggers query #2 (not gated) -> completes!
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if cErr := <-errCh; cErr != nil {
			t.Fatalf("expected Step 2 to finish cleanly for devops after re-query, got %v", cErr)
		}

		finalSnap := mgr.MCPSnapshot(sess.ID)
		devFinal, ok := findMCPServer(finalSnap.Servers, "devops", false)
		if !ok || devFinal.Status != MCPStatusConnected || devFinal.AuthOp != nil {
			t.Fatalf("expected devops connected with cleared AuthOp, got %+v", devFinal)
		}
		billFinal, ok := findMCPServer(finalSnap.Servers, "billing", false)
		if !ok || billFinal.Status != MCPStatusForbidden || billFinal.ErrorKind != MCPErrorForbidden403 ||
			billFinal.IncidentSeq != billInc.IncidentSeq || !slices.Equal(billFinal.MissingScopes, []string{"billing:write"}) {
			t.Fatalf("H5 violation: target re-query wiped sibling billing 403 incident: %+v", billFinal)
		}
		if remFinal, exists := findMCPServer(finalSnap.Servers, "removed-srv", false); exists {
			t.Fatalf("H5 violation: target re-query resurrected deleted sibling removed-srv: %+v", remFinal)
		}
	})

	t.Run("target_receives_403_during_second_requery_preserves_403_and_reports_unconfirmed", func(t *testing.T) {
		sig1 := filepath.Join(t.TempDir(), "h5_2_sig1")
		rel1 := filepath.Join(t.TempDir(), "h5_2_rel1")
		sig2 := filepath.Join(t.TempDir(), "h5_2_sig2")
		rel2 := filepath.Join(t.TempDir(), "h5_2_rel2")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
		t.Setenv("FAKE_CLAUDE_EXTRA_SERVERS", "billing")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sig1)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", rel1)
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL_2", sig2)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE_2", rel2)

		proj := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "h5-s2", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}

		type res struct {
			note string
			err  error
		}
		resCh := make(chan res, 1)
		go func() {
			_, note, cErr := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			resCh <- res{note: note, err: cErr}
		}()

		waitFile := func(path, label string) {
			t.Helper()
			dl := time.Now().Add(4 * time.Second)
			for time.Now().Before(dl) {
				if _, err := os.Stat(path); err == nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %s", label)
		}

		// Pause query #1 -> inject OAuth incident on devops -> release query #1 -> triggers query #2!
		waitFile(sig1, "query #1")
		mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorOAuthExpired, "first incident", nil)
		_ = os.WriteFile(rel1, []byte("go1"), 0o600)

		// Pause query #2 -> inject fresh 403 on devops -> release query #2 (returns stale connected)!
		waitFile(sig2, "query #2")
		mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorForbidden403, "HTTP 403 missing scope: deploy:prod", []string{"deploy:prod"})
		_ = os.WriteFile(rel2, []byte("go2"), 0o600)

		got := <-resCh
		if got.err == nil || !strings.Contains(got.note, "尚未确认") {
			t.Fatalf("H5 violation: expected unconfirmed error when devops got 403 during re-query, got note=%q err=%v", got.note, got.err)
		}
		devFinal, ok := findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		if !ok || devFinal.Status != MCPStatusForbidden || devFinal.ErrorKind != MCPErrorForbidden403 ||
			devFinal.AuthOp != nil || !slices.Equal(devFinal.MissingScopes, []string{"deploy:prod"}) {
			t.Fatalf("H5 violation: stale re-query overwrote newer 403 on devops: %+v", devFinal)
		}
	})
}

// TestF4CodexLateReloadErrorDoesNotOverwriteNewerLastError verifies that a late-arriving
// Codex ReloadMCP failure returns the error to its caller without overwriting a newer
// snapshot's LastError or advancing LastRefreshSeq.
func TestF4CodexLateReloadErrorDoesNotOverwriteNewerLastError(t *testing.T) {
	exe := testExecutable(t)
	started := filepath.Join(t.TempDir(), "codex_err_started")
	release := filepath.Join(t.TempDir(), "codex_err_release")
	ws := t.TempDir()

	ab := &ACPBackend{
		Info: DiscoveredACP{
			ID:     "acp:codex-acp",
			Name:   "Codex (ACP)",
			Binary: "codex-acp",
			Path:   exe,
			Env: map[string]string{
				"GO_WANT_FAKE_CODEX_ACP":          "1",
				"FAKE_CODEX_ACP_RELOAD_MODE":      "delayed_fail",
				"FAKE_CODEX_ACP_RELOAD_STARTED":   started,
				"FAKE_CODEX_ACP_RELOAD_HOLD_FILE": release,
			},
		},
	}
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	t.Cleanup(mgr.Close)
	mgr.RegisterBackend(ab)
	sess := &Session{ID: "f4-codex-err", WorkspaceRoot: ws, BackendID: ab.ID(), BackendKind: BackendACP, Mode: ModeAgent}
	mgr.PutSession(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ab.RunTurn(ctx, TurnRequest{SessionID: sess.ID, PrimaryRoot: ws, Prompt: "hi", Mode: ModeAgent}, func(Event) {}); err != nil {
		t.Fatalf("seed codex turn: %v", err)
	}
	mgr.mu.Lock()
	mgr.mcpRuntime[sess.ID] = &MCPSessionSnapshot{
		SessionID:   sess.ID,
		BackendID:   ab.ID(),
		BackendKind: BackendACP,
		ActiveProc:  true,
		Servers:     []MCPServerStatus{{Name: "linear", Scope: "user", Status: MCPStatusNeedsReload, ConfigRev: 1}},
	}
	mgr.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		_, _, err := mgr.ReconnectMCP(ctx, sess.ID, "")
		errCh <- err
	}()
	dl := time.Now().Add(4 * time.Second)
	for time.Now().Before(dl) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatal("timed out waiting for delayed Codex reload to start")
	}

	// Newer config change updates snapshot cleanly BEFORE delayed Codex failure returns!
	mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
		{ClientID: "codex", Scope: "user", RawName: "linear", Deleted: false},
	})
	mgr.mu.Lock()
	mgr.mcpRuntime[sess.ID].LastError = "newer-clean-state"
	mgr.touchMCPSnapshotLocked(mgr.mcpRuntime[sess.ID])
	mgr.mu.Unlock()

	_ = os.WriteFile(release, []byte("go"), 0o600)
	if err := <-errCh; err == nil {
		t.Fatal("expected delayed Codex reload to return error to caller")
	}
	if gotErr := mgr.MCPSnapshot(sess.ID).LastError; gotErr != "newer-clean-state" {
		t.Fatalf("F4 violation: late Codex reload error overwrote newer LastError: got %q want %q", gotErr, "newer-clean-state")
	}
}

// TestI3ToggleEnableNewerRefreshSyncsWithoutConfigChangeAndRejectsAfterConfigChange verifies I3:
//   - When ToggleMCP(true) is confirmed by a newer RefreshMCPStatus with NO config change
//     (same configSourceRev), it syncs sibling s2 in the same project (isolating s3) and returns nil.
//   - When a mid-flight config change bumps configSourceRev and a newer RefreshMCPStatus later
//     returns same-named connected, the old ToggleMCP(true) MUST return ErrStaleMCPOpBinding
//     and MUST NOT clear s2.DisabledInProject!
func TestI3ToggleEnableNewerRefreshSyncsWithoutConfigChangeAndRejectsAfterConfigChange(t *testing.T) {
	exe := testExecutable(t)

	setupDisabled := func(t *testing.T, withConfigChange bool) (*Manager, *Session, *Session, *Session, string, string) {
		t.Helper()
		sigFile := filepath.Join(t.TempDir(), "i3_sig")
		relFile := filepath.Join(t.TempDir(), "i3_rel")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_GATE_ONLY_FIRST", "1")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "disabled")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sigFile)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", relFile)

		proj := t.TempDir()
		projOther := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)

		s1 := &Session{ID: "i3-s1", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		s2 := &Session{ID: "i3-s2", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		s3 := &Session{ID: "i3-s3", WorkspaceRoot: projOther, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(s1)
		mgr.PutSession(s2)
		mgr.PutSession(s3)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, s1, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn: %v", err)
		}
		mgr.mu.Lock()
		mgr.mcpRuntime[s2.ID] = &MCPSessionSnapshot{
			SessionID:   s2.ID,
			BackendID:   cb.ID(),
			BackendKind: BackendClaudeCLI,
			Servers:     []MCPServerStatus{{Name: "devops", Scope: "user", Status: MCPStatusDisabled, DisabledInProject: true, ConfigRev: 51}},
		}
		mgr.mcpRuntime[s3.ID] = &MCPSessionSnapshot{
			SessionID:   s3.ID,
			BackendID:   cb.ID(),
			BackendKind: BackendClaudeCLI,
			Servers:     []MCPServerStatus{{Name: "devops", Scope: "user", Status: MCPStatusDisabled, DisabledInProject: true, ConfigRev: 52}},
		}
		mgr.mu.Unlock()
		_ = withConfigChange
		return mgr, s1, s2, s3, sigFile, relFile
	}

	t.Run("enable_without_config_change_syncs_sibling_and_isolates_other_project", func(t *testing.T) {
		mgr, s1, s2, s3, sigFile, relFile := setupDisabled(t, false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := mgr.ToggleMCP(ctx, s1.ID, "devops", true)
			errCh <- err
		}()
		dl := time.Now().Add(4 * time.Second)
		for time.Now().Before(dl) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for ToggleMCP(true) QueryMCPStatus")
		}

		// Newer RefreshMCPStatus confirms devops=connected with ZERO config change!
		if _, err := mgr.RefreshMCPStatus(ctx, s1.ID); err != nil {
			t.Fatalf("newer RefreshMCPStatus: %v", err)
		}
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-errCh; err != nil {
			t.Fatalf("I3 violation: confirmed enable without config change should succeed, got %v", err)
		}
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || dev2.DisabledInProject || dev2.Status == MCPStatusDisabled {
			t.Fatalf("I3 violation: sibling s2 should be synced to enabled: %+v", dev2)
		}
		if dev3, ok := findMCPServer(mgr.MCPSnapshot(s3.ID).Servers, "devops", false); !ok || !dev3.DisabledInProject || dev3.Status != MCPStatusDisabled {
			t.Fatalf("I3 violation: other-project s3 must stay disabled: %+v", dev3)
		}
	})

	t.Run("enable_after_config_change_and_newer_connected_refresh_rejects_and_skips_broadcast", func(t *testing.T) {
		mgr, s1, s2, _, sigFile, relFile := setupDisabled(t, true)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := mgr.ToggleMCP(ctx, s1.ID, "devops", true)
			errCh <- err
		}()
		dl := time.Now().Add(4 * time.Second)
		for time.Now().Before(dl) {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(sigFile); err != nil {
			t.Fatal("timed out waiting for ToggleMCP(true) QueryMCPStatus")
		}

		// Config changes mid-flight (bumping configSourceRev!), THEN a newer RefreshMCPStatus
		// returns same-named connected! Old ToggleMCP(true) MUST reject and NOT broadcast to s2!
		mgr.NotifyMCPConfigNodesChanged([]MCPConfigNodeChange{
			{ClientID: "claude", Scope: "user", RawName: "devops", Deleted: false},
		})
		if _, err := mgr.RefreshMCPStatus(ctx, s1.ID); err != nil {
			t.Fatalf("newer RefreshMCPStatus after config change: %v", err)
		}
		_ = os.WriteFile(relFile, []byte("go"), 0o600)
		if err := <-errCh; !errors.Is(err, ErrStaleMCPOpBinding) {
			t.Fatalf("I3 violation: expected ErrStaleMCPOpBinding after config change + connected refresh, got %v", err)
		}
		if dev2, ok := findMCPServer(mgr.MCPSnapshot(s2.ID).Servers, "devops", false); !ok || !dev2.DisabledInProject || dev2.Status != MCPStatusDisabled {
			t.Fatalf("I3 violation: stale enable after config change must NOT clear sibling s2 DisabledInProject: %+v", dev2)
		}
	})
}

// TestI4CompleteMCPAuthStep2RequeryErrorPreservesNewer403Incident verifies I4:
// When a new 403 incident is recorded on target A during Step 2 (either during Query #1
// triggering Re-query #2, or during Re-query #2 itself) AND Re-query #2 fails with a
// control error (keeping the proc alive), Step 2 MUST preserve A's Status=MCPStatusForbidden,
// ErrorKind=MCPErrorForbidden403, MissingScopes, and IncidentSeq (NEVER overwriting Status
// to MCPStatusNeedsReload), clear AuthOp, record the query error as diagnostic in LastError,
// and return unconfirmed.
func TestI4CompleteMCPAuthStep2RequeryErrorPreservesNewer403Incident(t *testing.T) {
	runCase := func(t *testing.T, record403InQuery1 bool) {
		t.Helper()
		exe := testExecutable(t)
		sig1 := filepath.Join(t.TempDir(), "i4_sig1")
		rel1 := filepath.Join(t.TempDir(), "i4_rel1")
		sig2 := filepath.Join(t.TempDir(), "i4_sig2")
		rel2 := filepath.Join(t.TempDir(), "i4_rel2")
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_MODE", "gate_status")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
		t.Setenv("FAKE_CLAUDE_EXTRA_SERVERS", "billing")
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL", sig1)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE", rel1)
		t.Setenv("FAKE_CLAUDE_STATUS_SIGNAL_2", sig2)
		t.Setenv("FAKE_CLAUDE_STATUS_RELEASE_2", rel2)
		t.Setenv("FAKE_CLAUDE_FAIL_STATUS_2", "1")

		proj := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		t.Cleanup(mgr.Close)
		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "i4-sess", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}

		type compOut struct {
			snap MCPSessionSnapshot
			note string
			err  error
		}
		resCh := make(chan compOut, 1)
		go func() {
			snap, note, cErr := mgr.CompleteMCPAuth(ctx, binding, 0, nil)
			resCh <- compOut{snap: snap, note: note, err: cErr}
		}()

		waitFile := func(path, label string) {
			t.Helper()
			dl := time.Now().Add(4 * time.Second)
			for time.Now().Before(dl) {
				if _, err := os.Stat(path); err == nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %s", label)
		}

		// Query #1 paused -> record incident on devops -> release query #1 -> triggers query #2!
		waitFile(sig1, "query #1")
		var expectedInc MCPServerStatus
		if record403InQuery1 {
			mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorForbidden403, "HTTP 403 during query #1", []string{"deploy:prod"})
			expectedInc, _ = findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		} else {
			mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorOAuthExpired, "first incident", nil)
		}
		_ = os.WriteFile(rel1, []byte("go1"), 0o600)

		// Query #2 paused -> optionally record fresh 403 during query #2 -> release query #2 (fails)!
		waitFile(sig2, "query #2")
		if !record403InQuery1 {
			mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorForbidden403, "HTTP 403 missing scope: deploy:prod", []string{"deploy:prod"})
			expectedInc, _ = findMCPServer(mgr.MCPSnapshot(sess.ID).Servers, "devops", false)
		}
		_ = os.WriteFile(rel2, []byte("go2"), 0o600)

		got := <-resCh
		if got.err == nil || !strings.Contains(got.note, "尚未确认") {
			t.Fatalf("I4 violation: expected unconfirmed error, got note=%q err=%v", got.note, got.err)
		}
		finalSnap := mgr.MCPSnapshot(sess.ID)
		if !strings.Contains(finalSnap.LastError, "simulated mcp_status control failure") {
			t.Fatalf("I4 violation: expected query failure diagnostic preserved in LastError, got %q", finalSnap.LastError)
		}
		devFinal, ok := findMCPServer(finalSnap.Servers, "devops", false)
		if !ok || devFinal.Status != MCPStatusForbidden || devFinal.ErrorKind != MCPErrorForbidden403 ||
			devFinal.IncidentSeq != expectedInc.IncidentSeq || devFinal.AuthOp != nil ||
			!slices.Equal(devFinal.MissingScopes, []string{"deploy:prod"}) {
			t.Fatalf("I4 violation: failed re-query overwrote recorded 403 state: %+v", devFinal)
		}
	}

	t.Run("incident_during_requery_2_preserved_on_requery_2_error", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("incident_during_query_1_preserved_on_requery_2_error", func(t *testing.T) {
		runCase(t, true)
	})
}

// TestClaudeAIConnectorDeferredBrowserPolling verifies that when `claude mcp login`
// exits 0 immediately for a claude.ai cloud connector ("Once authorized on claude.ai...")
// and initial mcp_reconnect still reports `Server status: needs-auth`, Gode enters
// `awaiting_browser` stage and auto-polls until connected (no second click required!),
// and if polling times out it returns ErrMCPAuthAwaitingBrowser while keeping NeedsAuth.
func TestClaudeAIConnectorDeferredBrowserPolling(t *testing.T) {
	t.Run("auto_polls_until_connected_on_single_click", func(t *testing.T) {
		exe := testExecutable(t)
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_PRIMARY_NAME", "claude.ai Gendo")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
		t.Setenv("FAKE_CLAUDE_RECONNECT_NEEDS_AUTH_COUNT", "2")

		proj := t.TempDir()
		var sawAwaitingBrowser atomic.Bool
		var mgr *Manager
		mgr = NewManager(nil, NewSessionStore(t.TempDir()), func() {
			if mgr == nil {
				return
			}
			if srv, ok := findMCPServer(mgr.MCPSnapshot("s-cloud-ok").Servers, "claude.ai Gendo", false); ok &&
				srv.AuthOp != nil && srv.AuthOp.Stage == "awaiting_browser" {
				sawAwaitingBrowser.Store(true)
			}
		})
		mgr.mcpHomeDir = t.TempDir()
		mgr.mcpDeferredPollInterval = 20 * time.Millisecond
		mgr.mcpDeferredPollTimeout = 3 * time.Second
		t.Cleanup(mgr.Close)

		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-cloud-ok", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn: %v", err)
		}

		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "claude.ai Gendo", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		cliOut := "Opening browser to authorize \"claude.ai Gendo\"...\nOnce authorized on claude.ai, the connector will be available the next time you start Claude Code."
		snap, _, compErr := mgr.CompleteMCPAuthWithOutput(ctx, binding, 0, cliOut, nil)
		if compErr != nil {
			t.Fatalf("expected deferred browser poll to succeed on single click, got %v", compErr)
		}
		if !sawAwaitingBrowser.Load() {
			t.Fatal("expected AuthOp.Stage to enter awaiting_browser during deferred polling")
		}
		srv, ok := findMCPServer(snap.Servers, "claude.ai Gendo", false)
		if !ok || srv.Status != MCPStatusConnected || srv.AuthOp != nil {
			t.Fatalf("expected claude.ai Gendo connected with cleared AuthOp, got %+v", srv)
		}
	})

	t.Run("poll_timeout_keeps_needs_auth_and_returns_awaiting_browser", func(t *testing.T) {
		exe := testExecutable(t)
		t.Setenv("GO_WANT_FAKE_CLAUDE_MCP", "1")
		t.Setenv("FAKE_CLAUDE_PRIMARY_NAME", "claude.ai Zoom for Claude")
		t.Setenv("FAKE_CLAUDE_DEVOPS_STATUS", "needs-auth")
		t.Setenv("FAKE_CLAUDE_RECONNECT_NEEDS_AUTH_COUNT", "99")

		proj := t.TempDir()
		mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
		mgr.mcpHomeDir = t.TempDir()
		mgr.mcpDeferredPollInterval = 15 * time.Millisecond
		mgr.mcpDeferredPollTimeout = 60 * time.Millisecond
		t.Cleanup(mgr.Close)

		cb := &ClaudeCLIBackend{BinaryPath: exe, PersistentStream: true}
		mgr.RegisterBackend(cb)
		sess := &Session{ID: "s-cloud-to", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
		mgr.PutSession(sess)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.SendPromptWait(ctx, sess, cb.ID(), "init", nil); err != nil {
			t.Fatalf("seed turn: %v", err)
		}
		binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "claude.ai Zoom for Claude", false)
		if err != nil {
			t.Fatalf("BeginMCPAuth: %v", err)
		}
		snap, _, compErr := mgr.CompleteMCPAuthWithOutput(ctx, binding, 0, "Once authorized on claude.ai", nil)
		if !errors.Is(compErr, ErrMCPAuthAwaitingBrowser) {
			t.Fatalf("expected ErrMCPAuthAwaitingBrowser on poll timeout, got %v", compErr)
		}
		srv, ok := findMCPServer(snap.Servers, "claude.ai Zoom for Claude", false)
		if !ok || srv.Status != MCPStatusNeedsAuth || srv.AuthOp != nil {
			t.Fatalf("expected Status=MCPStatusNeedsAuth (not AuthFailed) after poll timeout, got %+v", srv)
		}
	})
}

func TestRunMCPLoginCLIAllocatesPTYOnUnix(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("PTY allocation test applies to macOS and Linux")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	code, out, err := RunMCPLoginCLI(ctx, []string{"/bin/sh", "-c", `test -t 0 && test -t 1 && printf '\033[32mpty-ready\033[0m\n'`}, t.TempDir(), nil)
	if err != nil || code != 0 {
		t.Fatalf("RunMCPLoginCLI expected PTY (isatty 0 & 1), got code=%d out=%q err=%v", code, out, err)
	}
	if out != "pty-ready" {
		t.Fatalf("expected sanitized PTY output %q, got %q", "pty-ready", out)
	}

	// Verify context cancellation terminates a hanging PTY child promptly.
	cancelCtx, cancelChild := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, runErr := RunMCPLoginCLI(cancelCtx, []string{"/bin/sh", "-c", "sleep 30"}, t.TempDir(), nil)
		done <- runErr
	}()
	time.Sleep(120 * time.Millisecond)
	cancelChild()
	select {
	case runErr := <-done:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("expected context.Canceled on PTY cancel, got %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunMCPLoginCLI hung after context cancel")
	}
}

func TestCompleteMCPAuthWithOutputSurfacesSanitizedCLIError(t *testing.T) {
	proj := t.TempDir()
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	mgr.mcpHomeDir = t.TempDir()
	t.Cleanup(mgr.Close)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cb := &ClaudeCLIBackend{BinaryPath: exe}
	mgr.RegisterBackend(cb)
	sess := &Session{ID: "s-err-out", WorkspaceRoot: proj, BackendID: cb.ID(), BackendKind: BackendClaudeCLI, Mode: ModeAgent}
	mgr.PutSession(sess)
	mgr.RecordMCPAuthIncident(sess.ID, "devops", MCPErrorOAuthExpired, "OAuth token expired", nil)

	binding, _, _, err := mgr.BeginMCPAuth(sess.ID, "devops", false)
	if err != nil {
		t.Fatalf("BeginMCPAuth: %v", err)
	}

	rawOut := "\x1b[31mCouldn't complete authentication for \"devops\": SDK auth failed with Bearer secret_token_123456\x1b[0m\r\n"
	snap, note, compErr := mgr.CompleteMCPAuthWithOutput(context.Background(), binding, 1, rawOut, errors.New("exit status 1"))
	if compErr == nil {
		t.Fatal("expected error from failed CompleteMCPAuthWithOutput")
	}
	if strings.Contains(note, "secret_token_123456") || strings.Contains(note, "\x1b[") {
		t.Fatalf("note leaked secret or ANSI escapes: %q", note)
	}
	if !strings.Contains(note, "SDK auth failed") || strings.Contains(note, "exit status 1") {
		t.Fatalf("expected sanitized CLI output in note instead of bare exit status 1, got %q", note)
	}
	srv, ok := findMCPServer(snap.Servers, "devops", false)
	if !ok || srv.Status != MCPStatusAuthFailed || !strings.Contains(srv.ErrorDetail, "SDK auth failed") {
		t.Fatalf("expected AuthFailed with sanitized CLI ErrorDetail, got %+v", srv)
	}
}
