package lsp

import (
	"encoding/json"
	"testing"
	"time"
)

func TestJavaProjectConfigurationUpdateNotification(t *testing.T) {
	h := newPipeHarness(t, nil)

	received := make(chan rpcMessage, 4)
	go func() {
		for {
			msg, _, err := h.readFromClient()
			if err != nil {
				return
			}
			received <- msg
		}
	}()

	// Empty and whitespace-only URIs must be clean no-ops returning nil and sending nothing.
	for _, blank := range []string{"", " ", "\t\r\n  "} {
		if err := h.client.JavaProjectConfigurationUpdate(blank); err != nil {
			t.Fatalf("JavaProjectConfigurationUpdate(%q) = %v, want nil", blank, err)
		}
	}

	const pomURI = "file:///workspace/pom.xml"
	if err := h.client.JavaProjectConfigurationUpdate(pomURI); err != nil {
		t.Fatalf("JavaProjectConfigurationUpdate(%q) = %v, want nil", pomURI, err)
	}

	assertNotification := func(wantURI string) {
		t.Helper()
		var msg rpcMessage
		select {
		case msg = <-received:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for java/projectConfigurationUpdate notification (%s)", wantURI)
		}
		if msg.JSONRPC != "2.0" {
			t.Fatalf("jsonrpc = %q, want %q", msg.JSONRPC, "2.0")
		}
		if msg.ID != nil {
			t.Fatalf("expected notification without id, got id=%s", string(*msg.ID))
		}
		if msg.Method != "java/projectConfigurationUpdate" {
			t.Fatalf("method = %q, want %q", msg.Method, "java/projectConfigurationUpdate")
		}
		var params map[string]any
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			t.Fatalf("unmarshal params %s: %v", msg.Params, err)
		}
		if len(params) != 1 || params["uri"] != wantURI {
			t.Fatalf("params = %s, want {\"uri\":%q}", msg.Params, wantURI)
		}
	}

	assertNotification(pomURI)

	// Another no-op followed by a padded URI proves the no-op emitted no message
	// and surrounding whitespace is trimmed before transmission.
	if err := h.client.JavaProjectConfigurationUpdate("   "); err != nil {
		t.Fatalf("JavaProjectConfigurationUpdate(whitespace) = %v, want nil", err)
	}
	const gradleURI = "file:///workspace/build.gradle"
	if err := h.client.JavaProjectConfigurationUpdate("  " + gradleURI + "\n"); err != nil {
		t.Fatalf("JavaProjectConfigurationUpdate(padded) = %v, want nil", err)
	}

	assertNotification(gradleURI)
}
