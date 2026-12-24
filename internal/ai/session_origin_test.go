package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestForkOfDocCommentIsAChat(t *testing.T) {
	store := NewSessionStore(t.TempDir())
	m := NewManager(nil, store, nil)
	defer m.Close()
	m.RegisterBackend(originBackend{})
	root := t.TempDir()
	comment := NewDraftSession(root, "origin", BackendOpenAICompat, "", ModeAgent, ApprovalReview)
	comment.Origin = OriginDocComment
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.SendPromptWait(ctx, comment, "origin", "你好", nil); err != nil {
		t.Fatal(err)
	}
	forked, err := m.ForkSession(root, comment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if list := store.List(root, ""); len(list) != 1 || list[0].ID != forked.ID {
		t.Fatalf("history lists %+v", list)
	}
	if comment.Fork(-1).Origin != "" {
		t.Fatal("Fork kept the origin")
	}
}

// The CLI's own history holds the conversations of comments too. They aren't
// chats to import.
func TestDocCommentSessionsAreNotOfferedForImport(t *testing.T) {
	projects, root := t.TempDir(), t.TempDir()
	write := func(id string) {
		dir := filepath.Join(projects, "-demo")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		line := func(role string) string {
			raw, _ := json.Marshal(map[string]any{"type": role, "sessionId": id, "cwd": root, "timestamp": "2026-12-20T10:00:00Z",
				"message": map[string]any{"role": role, "content": "你好 " + id}})
			return string(raw) + "\n"
		}
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(line("user")+line("assistant")), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("11111111-1111-4111-8111-111111111111")
	write("22222222-2222-4222-8222-222222222222")
	store := NewSessionStore(t.TempDir())
	s := NewDraftSession(root, "claude_cli", BackendClaudeCLI, "", ModeAgent, ApprovalReview)
	s.Origin, s.CLISessionID = OriginDocComment, "11111111-1111-4111-8111-111111111111"
	s.Messages = []Message{{ID: "u", Role: "user", Text: "你好", Done: true}}
	if err := store.Save(s); err != nil {
		t.Fatal(err)
	}
	items := ScanExternalSessions(context.Background(), ScanHistoryOptions{ClaudeProjectsDir: projects, SkipCodex: true, WorkspaceRoots: []string{root}, ExistingSessions: store.ListAll("")})
	if len(items) != 1 || items[0].ExternalID != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("offered %+v", items)
	}
}
