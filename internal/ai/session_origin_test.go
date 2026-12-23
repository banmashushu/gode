package ai

import (
	"context"
	"testing"
	"time"
)

type originBackend struct{}

func (originBackend) ID() string                        { return "origin" }
func (originBackend) Name() string                      { return "Origin" }
func (originBackend) Kind() BackendKind                 { return BackendOpenAICompat }
func (originBackend) Capabilities() BackendCapabilities { return BackendCapabilities{} }
func (originBackend) RunTurn(_ context.Context, _ TurnRequest, emit func(Event)) error {
	emit(Event{Kind: EventTextDelta, Text: "好"})
	return nil
}

func TestDocCommentSessionsStayOutOfHistory(t *testing.T) {
	store := NewSessionStore(t.TempDir())
	m := NewManager(nil, store, nil)
	defer m.Close()
	m.RegisterBackend(originBackend{})
	root := t.TempDir()
	chat := NewDraftSession(root, "origin", BackendOpenAICompat, "", ModeAgent, ApprovalReview)
	comment := NewDraftSession(root, "origin", BackendOpenAICompat, "", ModeAgent, ApprovalReview)
	comment.Origin = OriginDocComment
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range []*Session{chat, comment} {
		if err := m.SendPromptWait(ctx, s, "origin", "你好", nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{root, ""} {
		if list := store.List(scope, ""); len(list) != 1 || list[0].ID != chat.ID {
			t.Fatalf("history of %q lists %+v", scope, list)
		}
	}
	if s, err := store.Load(root, comment.ID); err != nil || s.Origin != OriginDocComment || len(s.Messages) != 2 {
		t.Fatalf("comment conversation: %+v %v", s, err)
	}
}
