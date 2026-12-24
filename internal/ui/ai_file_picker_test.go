package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

func TestChatAttachmentButton(t *testing.T) {
	app := chatTestApp(t)
	app.ai.input = "draft"
	dir := t.TempDir()
	png := selectedFile(t, dir, "photo.png", chatTestPNG(t))
	notes := selectedFile(t, dir, "notes.txt", []byte("test notes"))
	other := selectedFile(t, app.eng.RootDir(), "main.go", []byte("package main"))
	dialog := make(chan mygo.OpenDialogOptions, 1)
	ready := make(chan func(), 1)
	app.testPostUIHook = func(f func()) { ready <- f }
	app.ai.clipboardImageReader = func() ([]byte, string, error) { t.Error("picker read clipboard"); return nil, "", nil }
	app.ai.fileDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		dialog <- opts
		return []string{png, notes, other, notes, filepath.Join(dir, "gone")}, nil
	}
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	tt.SetClipboardData(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, chatTestPNG(t)))))
	chooseAdd(t, tt, "添加图片或文件")
	select {
	case opts := <-dialog:
		if !opts.Multiple || opts.Directory || len(opts.Filters) != 0 {
			t.Fatalf("expected unrestricted multi-file dialog, got %+v", opts)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing native file dialog")
	}
	app.submitAIComposer()
	if app.ai.input != "draft" || len(app.ensureActiveAISession().Messages) > 0 {
		t.Fatal("submitted a partial draft while files were loading")
	}
	select {
	case apply := <-ready:
		apply()
	case <-time.After(3 * time.Second):
		t.Fatal("file loading timed out")
	}
	tt.Frame()
	att := app.ai.attachments
	if len(att) != 3 || att[0].ImagePath != png || att[1].Content != "test notes" || att[2].Content != "package main" || app.ai.input != "draft" {
		t.Fatalf("unexpected files: %+v", att)
	}
	chatClick(t, tt, "预览图片 "+att[0].Label)
	if app.ai.images.full == nil || app.ai.images.full.bitmap == nil {
		t.Fatal("no preview for selected image")
	}
	chatClick(t, tt, "关闭图片预览")
	chatClick(t, tt, "移除附件 notes.txt")
	if len(app.ai.attachments) != 2 || app.ai.attachments[1].Path != other {
		t.Fatal("removed wrong attachment")
	}
	if _, err := os.Stat(notes); err != nil {
		t.Fatal("remove deleted source file")
	}
}

func TestChatFilePickerCancelAndLateResult(t *testing.T) {
	for _, switchChat := range []bool{false, true} {
		app := chatTestApp(t)
		original := app.ensureActiveAISession().Summary()
		app.ai.input = "draft"
		p := selectedFile(t, t.TempDir(), "data.log", []byte("log line"))
		ready := make(chan func(), 1)
		app.testPostUIHook = func(f func()) { ready <- f }
		app.ai.fileDialog = func(mygo.OpenDialogOptions) ([]string, error) {
			if switchChat {
				return []string{p}, nil
			}
			return nil, nil
		}
		tt := ui.NewTester(app.view, 1440, 900)
		tt.Frame()
		chooseAdd(t, tt, "添加图片或文件")
		select {
		case apply := <-ready:
			if switchChat {
				app.newAIDraftSession()
			}
			apply()
		case <-time.After(3 * time.Second):
			t.Fatal("picker timed out")
		}
		if switchChat {
			if app.ai.input != "" || len(app.ai.attachments) > 0 {
				t.Fatal("selection leaked into another conversation")
			}
			app.openSavedAISession(original)
		}
		if app.ai.filePick != nil || len(app.ai.attachments) > 0 || app.ai.input != "draft" {
			t.Fatal("cancelled selection changed the draft")
		}
	}
}

func TestChatFileIdentity(t *testing.T) {
	app := chatTestApp(t)
	for _, p := range []string{"api/notes.md", "web/notes.md", "api/notes.md"} {
		app.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: "notes.md", Path: p, Content: p})
	}
	if len(app.ai.attachments) != 2 || app.ai.attachments[1].Path != "web/notes.md" {
		t.Fatalf("same basename lost an attachment: %+v", app.ai.attachments)
	}
}

func TestChatMixedPRAttachments(t *testing.T) {
	app := chatTestApp(t)
	app.addAIAttachment(ai.ContextAttachment{Kind: "pr", Label: "PR #12", Content: "review context"})
	app.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: "notes.txt", Path: "notes.txt", Content: "notes"})
	tt := ui.NewTester(app.view, 1280, 820)
	tt.Frame()
	if _, ok := tt.Find("PR #12"); !ok {
		t.Fatal("missing PR attachment label")
	}
	chatClick(t, tt, "移除附件 notes.txt")
	if got := app.ai.attachments; len(got) != 1 || got[0].Kind != "pr" || got[0].Content != "review context" {
		t.Fatalf("removing the file changed PR context: %+v", got)
	}
}

func TestChatQueuedAttachments(t *testing.T) {
	app := chatTestApp(t)
	session := app.ensureActiveAISession()
	session.BackendID, session.BackendKind = "test", ai.BackendOpenAICompat
	hold := make(chan struct{})
	requests := make(chan ai.TurnRequest, 2)
	app.ai.mgr.RegisterBackend(&scriptedCapBackend{id: "test", onTurn: func(req ai.TurnRequest, emit func(ai.Event)) {
		requests <- req
		if req.Prompt == "first" {
			<-hold
		}
		emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	}})
	app.ai.input = "first"
	app.submitAIComposer()
	select {
	case <-requests:
	case <-time.After(3 * time.Second):
		close(hold)
		t.Fatal("first turn did not start")
	}
	app.ai.input = "follow-up"
	app.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: "notes.md", Path: "notes.md", Content: "attached text"})
	app.submitAIComposer()
	close(hold)
	select {
	case req := <-requests:
		if req.Prompt != "follow-up" || len(req.Attachments) != 1 || req.Attachments[0].Content != "attached text" || len(app.ai.attachments) != 0 {
			t.Fatalf("missing or stale follow-up attachments: %+v, draft: %+v", req.Attachments, app.ai.attachments)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing follow-up turn")
	}
	saved := waitForSavedChat(t, app, session, 4)
	if atts := saved.Messages[2].Attachments; len(atts) != 1 || atts[0].Content != "attached text" {
		t.Fatal("queued attachments missing from saved conversation")
	}
}

func selectedFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
