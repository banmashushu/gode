package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"gode/internal/engine"
)

// A deleted conversation's agent keeps new writers out of its folder until it
// has ended, and DetachedWriterIn tells for how long.
func TestDetachedWriterIn(t *testing.T) {
	dir := t.TempDir()
	eng, err := engine.New(dir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)

	started, end := make(chan struct{}), make(chan struct{})
	backend := &scheduledBackend{run: func(ctx context.Context, req TurnRequest, emit func(Event)) error {
		if req.Prompt == "next" {
			return nil
		}
		started <- struct{}{}
		<-ctx.Done()
		<-end // slow to stop
		return ctx.Err()
	}}
	notified := make(chan struct{}, 64)
	mgr := NewManager(eng, NewSessionStore(t.TempDir()), func() {
		select {
		case notified <- struct{}{}:
		default:
		}
	})
	defer mgr.Close()
	mgr.RegisterBackend(backend)

	send := func(mode AgentMode, approval ApprovalPolicy, prompt string) (*Session, error) {
		s := NewDraftSession(dir, backend.ID(), backend.Kind(), "", mode, approval)
		return s, mgr.SendPrompt(s, backend.ID(), prompt, nil, false)
	}
	remove := func(s *Session) {
		t.Helper()
		if err := mgr.DeleteSession(dir, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := send(ModeAsk, ApprovalReadOnly, "read")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	remove(reader)
	if mgr.DetachedWriterIn(dir) {
		t.Fatal("a reader counts as a writer")
	}
	writer, err := send(ModeAgent, ApprovalAuto, "write")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if mgr.DetachedWriterIn(dir) {
		t.Fatal("a conversation still open counts as detached")
	}

	remove(writer)
	if !mgr.DetachedWriterIn(dir) || mgr.DetachedWriterIn(t.TempDir()) {
		t.Fatal("the deleted writer is not seen, or seen in another folder")
	}
	if _, err := send(ModeAgent, ApprovalAuto, "next"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("a second writer got %v", err)
	}
	for len(notified) > 0 {
		<-notified
	}
	close(end)
	for deadline := time.After(10 * time.Second); mgr.DetachedWriterIn(dir); {
		select {
		case <-notified: // whoever waits for the folder learns that it is free
		case <-deadline:
			t.Fatal("still detached after the writer ended")
		}
	}
	if _, err := send(ModeAgent, ApprovalAuto, "next"); err != nil {
		t.Fatalf("the folder is not free: %v", err)
	}
}
