package ui

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
)

func TestAISidebarRestoresReviewTrayAndCheckpointRestoreButtonAcrossRestart(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	cpStorePath := filepath.Join(t.TempDir(), "ws-ai-checkpoints.json.gz")
	sessDir := t.TempDir()

	mainPath := filepath.Join(ws, "main.go")
	origMain := "package main\n\nfunc main() {\n\tprintln(\"before\")\n}\n"
	if err := os.WriteFile(mainPath, []byte(origMain), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Before restart: AI edits main.go and creates util.go inside a checkpoint turn.
	eng1, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New #1: %v", err)
	}
	eng1.SetCheckpointStorePath(cpStorePath)

	sessStore1 := ai.NewSessionStore(sessDir)
	sess := ai.NewDraftSession(ws, "fake", ai.BackendOpenAICompat, "test-model", ai.ModeAgent, ai.ApprovalReview)
	cpID := eng1.BeginCheckpointTurn(sess.ID, "cp-restart-1", "update main and add util")
	if _, err := eng1.EditFile(context.Background(), engine.EditRequest{
		Path:    "main.go",
		OldText: `println("before")`,
		NewText: `println("after")`,
	}); err != nil {
		t.Fatalf("EditFile: %v", err)
	}
	if err := eng1.SaveFile(context.Background(), "main.go"); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	utilPath := filepath.Join(ws, "util.go")
	if _, err := eng1.CreateWorkspaceFile(context.Background(), "util.go", "package main\n\nfunc util() {}\n"); err != nil {
		t.Fatalf("CreateWorkspaceFile: %v", err)
	}
	eng1.EndCheckpointTurn(cpID)

	sess.Messages = []ai.Message{
		{
			ID:           "m-user-1",
			Role:         "user",
			Text:         "帮我修改 main.go 并新增 util.go",
			Done:         true,
			CheckpointID: cpID,
		},
		{
			ID:   "m-asst-1",
			Role: "assistant",
			Done: true,
			Blocks: []ai.ContentBlock{
				{Type: "text", Text: "已完成修改。"},
			},
		},
	}
	if err := sessStore1.Save(sess); err != nil {
		t.Fatalf("save AI session: %v", err)
	}
	if err := eng1.FlushCheckpointState(); err != nil {
		t.Fatalf("FlushCheckpointState: %v", err)
	}
	_ = eng1.Close()

	// 2. Simulated restart/update: brand-new Engine + App load persisted AI session & checkpoints.
	eng2, err := engine.New(ws, "test")
	if err != nil {
		t.Fatalf("engine.New #2: %v", err)
	}
	defer eng2.Close()
	eng2.SetCheckpointStorePath(cpStorePath)
	if err := eng2.LoadCheckpointState(); err != nil {
		t.Fatalf("LoadCheckpointState: %v", err)
	}

	app := NewApp(eng2, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	app.initAI()
	sessStore2 := ai.NewSessionStore(sessDir)
	app.ai.mgr = ai.NewManager(eng2, sessStore2, nil)
	loaded, err := sessStore2.Load(ws, sess.ID)
	if err != nil {
		t.Fatalf("reload AI session: %v", err)
	}
	app.ai.mgr.PutSession(loaded)
	app.ai.activeID = loaded.ID
	app.ai.show = true

	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()

	// Both the "2 文件待审阅" Review Tray and the "回到此处" checkpoint button must reappear!
	if !tt.HasText("2 文件待审阅") {
		t.Fatalf("expected restored review tray '2 文件待审阅' after restart; texts=%v", tt.Texts())
	}
	if !tt.HasText("回到此处") {
		t.Fatalf("expected restored '回到此处' checkpoint button after restart; texts=%v", tt.Texts())
	}

	// Clicking "回到此处" must rewind both main.go and AI-created util.go cleanly.
	if err := tt.Click("回到此处"); err != nil {
		t.Fatalf("click '回到此处': %v", err)
	}
	tt.Frame()

	gotMain, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if string(gotMain) != origMain {
		t.Fatalf("main.go after restore = %q, want %q", string(gotMain), origMain)
	}
	if _, err := os.Stat(utilPath); !os.IsNotExist(err) {
		t.Fatalf("util.go should be removed after checkpoint restore, stat err = %v", err)
	}
	if revs := eng2.AgentEditedReviews(); len(revs) != 0 {
		t.Fatalf("expected 0 pending reviews after restore, got %+v", revs)
	}
}
