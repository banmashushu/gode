package ui

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/voice"
)

func chatTestApp(t *testing.T) *App {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	eng, err := engine.New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	eng.SetAutoStartLSP(false)
	app := newAppWithOptions(eng, "", filepath.Join(home, "settings.json"), true, false)
	app.ai.show = true
	app.ai.width = 470
	t.Cleanup(func() {
		app.stopAllTimers()
		app.cleanupPerAppCaches()
		app.closePlugins()
		app.ai.mgr.Close()
		eng.Close()
	})
	return app
}

func chatClick(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatalf("click %q: %v (%v)", label, err, tt.Texts())
	}
	tt.Advance(200 * time.Millisecond)
	tt.Frame()
}

// The backend can emit its last event before the manager finishes saving
// the conversation. Don't tear down the test workspace during that write.
func waitForSavedChat(t *testing.T, app *App, s *ai.Session, messages int) *ai.Session {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		saved, err := app.ai.mgr.Store().Load(s.WorkspaceRoot, s.ID)
		if err == nil && len(saved.Messages) == messages && saved.Messages[messages-1].Done {
			return saved
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d persisted messages with a completed reply: %v", messages, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestChatNextPromptIsEditableAndDoesNotSend(t *testing.T) {
	app := chatTestApp(t)
	app.cfg.AI.GenerateFollowUps = true
	app.syncAIBackends()
	sess := app.ensureActiveAISession()
	sess.BackendID = "suggest"
	sess.Mode = ai.ModeAsk
	mock := &scriptedCapBackend{id: sess.BackendID, onTurn: func(r ai.TurnRequest, emit func(ai.Event)) {
		reply := "返回的金额包含税费。"
		if r.DisableTools {
			reply = `["税费怎么计算？","退货时税费如何处理？"]`
		}
		emit(ai.Event{Kind: ai.EventTextDelta, Text: reply})
		emit(ai.Event{Kind: ai.EventDone})
	}}
	app.ai.mgr.RegisterBackend(mock)
	app.ai.input = "金额包含税费吗？"
	app.submitAIComposer()
	waitForSavedChat(t, app, sess, 2)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got, pending := app.ai.mgr.ModelFollowUps(sess.ID); !pending && len(got) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no suggested prompts")
		}
		time.Sleep(time.Millisecond)
	}
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chatClick(t, tt, "退货时税费如何处理？")
	tt.Type("请举例。")
	tt.Frame()
	if app.ai.input != "退货时税费如何处理？请举例。" || len(mock.prompts) != 2 || tt.HasText("税费怎么计算？") {
		t.Fatalf("unexpected draft %q or extra request %d", app.ai.input, len(mock.prompts))
	}
	app.ai.input = ""
	app.ai.attachments = []ai.ContextAttachment{{Kind: "file", Label: "draft.txt", Content: "draft"}}
	tt.Frame()
	if tt.HasText("税费怎么计算？") {
		t.Fatal("suggestions could send an unrelated attachment")
	}
}

func TestChatDraftStaysInOriginalConversation(t *testing.T) {
	app := chatTestApp(t)
	first := app.ensureActiveAISession()
	first.Messages = []ai.Message{{Role: "user", Text: "First", Done: true}}
	app.ai.input = "draft from voice"
	app.addAIAttachment(ai.ContextAttachment{Kind: "file", Label: "notes.md", Content: "private draft"})
	second := app.newAIDraftSession()
	if len(app.ai.attachments) != 0 || app.ai.input != "" {
		t.Fatal("new chat inherited the previous draft")
	}
	app.ai.input = "another question"
	app.openSavedAISession(first.Summary())
	if app.ai.input != "draft from voice" || len(app.ai.attachments) != 1 || app.ai.attachments[0].Content != "private draft" {
		t.Fatal("draft was lost when switching back")
	}
	app.openSavedAISession(second.Summary())
	if app.ai.input != "another question" || len(app.ai.attachments) != 0 {
		t.Fatal("draft crossed chats")
	}
}

func TestChatRenameFromHeader(t *testing.T) {
	app := chatTestApp(t)
	sess := app.ensureActiveAISession()
	sess.Title = "旧标题"
	sess.Messages = []ai.Message{{ID: "m", Role: "user", Text: "hello", Done: true}}
	if err := app.ai.mgr.Store().Save(sess); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chatClick(t, tt, "重命名对话")
	tt.Type("  会员报表  ")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	got, err := app.ai.mgr.Store().Load(sess.WorkspaceRoot, sess.ID)
	if err != nil || got.Title != "会员报表" || len(got.Messages) != 1 || !tt.HasText("会员报表") {
		t.Fatalf("rename lost title or content: %+v %v", got, err)
	}
	chatClick(t, tt, "重命名对话")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("取消")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ai.renamingID != "" || app.ai.activeID != sess.ID || sess.Title != "会员报表" {
		t.Fatal("cancel changed the session")
	}
	chatClick(t, tt, "重命名对话")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("   ")
	chatClick(t, tt, "保存")
	if app.ai.renamingID != sess.ID || sess.Title != "会员报表" || !tt.HasText("请输入对话标题") {
		t.Fatal("empty rename was accepted")
	}
}

func chatTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 90, 50))
	for i := 0; i < len(img.Pix); i += 4 {
		img.SetRGBA(i/4%90, i/4/90, color.RGBA{R: 200, G: 45, B: 22, A: 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestChatClipboardPreviewAndRemove(t *testing.T) {
	app := chatTestApp(t)
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chatClick(t, tt, "对话输入框")
	tt.SetClipboard("保留文字")
	tt.Key(ui.Cmd, ui.KeyV)
	tt.SetClipboardData(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, chatTestPNG(t)))))
	tt.Key(ui.Cmd, ui.KeyV)
	tt.Frame()
	if len(app.ai.attachments) != 1 || app.ai.input != "保留文字" {
		t.Fatalf("paste: %q %v", app.ai.input, app.ai.attachments)
	}
	att := app.ai.attachments[0]
	t.Cleanup(func() { _ = os.Remove(att.ImagePath) })
	chatClick(t, tt, "预览图片 "+att.Label)
	if !tt.HasText(att.Label) || app.ai.images.full == nil || app.ai.images.full.bitmap == nil {
		t.Fatal("preview not open")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	chatClick(t, tt, "移除图片 "+att.Label)
	if app.ai.images.full != nil || len(app.ai.attachments) != 0 || app.ai.input != "保留文字" {
		t.Fatal("remove affected prompt")
	}
	if _, err := os.Stat(att.ImagePath); err != nil {
		t.Fatal("removing attachment deleted source")
	}
}

func TestChatSentImageAndIconSend(t *testing.T) {
	app := chatTestApp(t)
	sess := app.ensureActiveAISession()
	sess.BackendID = "test"
	sess.BackendKind = ai.BackendOpenAICompat
	sess.Title = "自定义标题"
	received := make(chan ai.TurnRequest, 1)
	app.ai.mgr.RegisterBackend(&scriptedCapBackend{id: "test", onTurn: func(r ai.TurnRequest, emit func(ai.Event)) {
		received <- r
		emit(ai.Event{Kind: ai.EventDone, StopReason: "stop"})
	}})
	att := ai.ContextAttachment{Kind: "image", Label: "example", DataBase64: base64.StdEncoding.EncodeToString(chatTestPNG(t))}
	app.addAIAttachment(att)
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	chatClick(t, tt, "发送消息")
	select {
	case r := <-received:
		if len(r.Attachments) != 1 || r.Attachments[0].DataBase64 != att.DataBase64 {
			t.Fatal("lost attached image")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send icon did not submit")
	}
	waitForSavedChat(t, app, sess, 2)
	tt.Frame()
	if len(app.ai.attachments) != 0 || !tt.HasText("自定义标题") {
		t.Fatal("draft not cleared or name overwritten")
	}
	chatClick(t, tt, "预览图片 example")
	if app.ai.images.full == nil || app.ai.images.full.bitmap == nil {
		t.Fatal("missing sent-image preview")
	}
	chatClick(t, tt, "关闭图片预览")
	if app.ai.images.full != nil {
		t.Fatal("preview not dismissed")
	}
}

func TestChatImageFilesWithSameName(t *testing.T) {
	app := chatTestApp(t)
	for range 2 {
		path := filepath.Join(t.TempDir(), "image.png")
		if err := os.WriteFile(path, chatTestPNG(t), 0600); err != nil {
			t.Fatal(err)
		}
		if !app.attachAIImageFile(path) {
			t.Fatal("attach failed")
		}
	}
	if len(app.ai.attachments) != 2 {
		t.Fatal("same display name overwrote another file")
	}
	att := app.ai.attachments[0]
	if err := os.Remove(att.ImagePath); err != nil {
		t.Fatal(err)
	}
	if got := app.chatThumbnail(att); got == nil || got.err == nil {
		t.Fatal("missing file should have a fallback")
	}
	if got := app.chatThumbnail(app.ai.attachments[1]); got == nil || got.bitmap == nil {
		t.Fatal("wrong cached image")
	}
}

func TestChatIconControls(t *testing.T) {
	app := chatTestApp(t)
	app.ai.input = "draft"
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
	if _, ok := tt.Find("发送"); ok {
		t.Error("send still uses a text button")
	}
	if _, ok := tt.Find("发送消息"); !ok {
		t.Error("missing accessible send icon")
	}
	if _, ok := tt.Find("语音输入"); runtime.GOOS == "darwin" && !ok {
		t.Error("missing microphone action")
	}
}

func TestChatNarrowSidebar(t *testing.T) {
	app := chatTestApp(t)
	s := app.ensureActiveAISession()
	s.Title = "检查近期构建失败的原因"
	s.Model = "claude-opus-5.5"
	tt := ui.NewTester(app.view, 1280, 800)
	for _, w := range []float32{300, 380, 500} {
		app.ai.width = w
		tt.Frame()
		tt.Advance(300 * time.Millisecond)
		for _, label := range []string{addMenuLabel, "重命名对话", "发送消息", s.Title} {
			r, ok := tt.Find(label)
			minWidth := float32(3.6)
			if label == s.Title {
				minWidth = 42
			}
			if !ok || r.W < minWidth || r.X < 1280-w-1 || r.X+r.W > 1280 {
				t.Errorf("width %g clipped %s at %+v", w, label, r)
			}
		}
		if !tt.HasText("检查") {
			t.Errorf("width %g hides the conversation name", w)
		}
	}
}

func TestChatVoiceDraftAndCancellation(t *testing.T) {
	for _, action := range []string{"stop", "cancel", "switch", "hide", "transcribing", "denied"} {
		t.Run(action, func(t *testing.T) {
			app := chatTestApp(t)
			original := app.ensureActiveAISession().Summary()
			callbacks := make(chan func(), 16)
			app.testPostUIHook = func(f func()) { callbacks <- f }
			app.ai.voiceRunner = func(ctx context.Context, stop <-chan struct{}, report func(voice.Status)) (string, error) {
				if action == "denied" {
					return "", voice.ErrMicrophone
				}
				report(voice.Status{Phase: voice.Recording, Seconds: 3})
				select {
				case <-ctx.Done():
				case <-stop:
					report(voice.Status{Phase: voice.Transcribing})
					if action == "transcribing" {
						<-ctx.Done()
					}
				}
				// A late callback must not leak into another session.
				return "测试语音", nil
			}
			app.ai.input = "原草稿"
			tt := ui.NewTester(app.view, 1440, 900)
			tt.Frame()
			next := func() {
				t.Helper()
				select {
				case cb := <-callbacks:
					cb()
					tt.Frame()
				case <-time.After(2 * time.Second):
					t.Fatal("missing voice event")
				}
			}
			chatClick(t, tt, "语音输入")
			next()
			if action != "denied" && !tt.HasText("00:03") {
				t.Fatal("recording timer missing")
			}
			switch action {
			case "stop", "transcribing":
				chatClick(t, tt, "停止并转写")
				next()
				if !tt.HasText("转写中") {
					t.Fatal("missing transcription state")
				}
				if action == "transcribing" {
					chatClick(t, tt, "取消")
				}
			case "cancel":
				chatClick(t, tt, "取消")
			case "switch":
				chatClick(t, tt, "新建对话")
			case "hide":
				chatClick(t, tt, "关闭 AI 侧栏")
			}
			if action != "denied" {
				next()
			}
			if action == "switch" {
				if app.ai.input != "" {
					t.Fatal("voice draft crossed conversations")
				}
				app.openSavedAISession(original)
			}
			want := "原草稿"
			if action == "stop" {
				want += " 测试语音"
			}
			if app.ai.voice != nil || app.ai.input != want || len(app.ensureActiveAISession().Messages) != 0 {
				t.Fatalf("wrong draft or unexpected submission %q", app.ai.input)
			}
		})
	}
}

func TestChatNarrowRecorderTimer(t *testing.T) {
	app := chatTestApp(t)
	app.ai.width = aiSidebarMinW
	SetUILocale("en")
	t.Cleanup(func() { SetUILocale("zh-Hans") })
	app.ai.voice = &chatVoice{session: app.ai.activeID, cancel: func() {}, status: voice.Status{Phase: voice.Recording, Seconds: 15}}
	tt := ui.NewTester(app.view, 1280, 800)
	tt.Frame()
	if r, ok := tt.Find("00:15"); !ok || r.W < 30 {
		t.Fatalf("elapsed time hidden in narrow sidebar: %+v", r)
	}
}

func TestWelcomeRemovePreservesInvalidSettings(t *testing.T) {
	app := chatTestApp(t)
	broken := []byte(`{"recent_workspaces":["old"],"ai":`)
	if err := os.WriteFile(app.cfgPath, broken, 0600); err != nil {
		t.Fatal(err)
	}
	if app.forgetRecentProject("old") {
		t.Fatal("removal should fail on unreadable settings")
	}
	if data, err := os.ReadFile(app.cfgPath); err != nil || !bytes.Equal(broken, data) {
		t.Fatal("overwrote unreadable settings")
	}
}

func TestWelcomeRemoveRecentProjects(t *testing.T) {
	app := chatTestApp(t)
	app.ai.show = false
	root := app.eng.RootDir()
	dir := t.TempDir()
	path := filepath.Join(dir, "old-project")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(path, "keep.go")
	if err := os.WriteFile(sentinel, []byte("package keep"), 0600); err != nil {
		t.Fatal(err)
	}
	app.cfg.RecentWorkspaces = []string{root, path, filepath.Join(dir, "second")}
	if err := config.Save(app.cfgPath, app.cfg); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(app.view, 1280, 800)
	tt.Frame()
	chatClick(t, tt, "从最近项目移除 old-project")
	if app.eng.RootDir() != root || tt.HasText("old-project") || slices.Contains(config.Load(app.cfgPath).RecentWorkspaces, path) {
		t.Fatal("remove switched project or did not persist")
	}
	chatClick(t, tt, "清空列表")
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !tt.HasText("second") {
		t.Fatal("cancelling clear removed a project")
	}
	chatClick(t, tt, "清空列表")
	chatClick(t, tt, "确认清空")
	if tt.HasText("second") || len(config.Load(app.cfgPath).RecentWorkspaces) != 0 || app.eng.RootDir() != root {
		t.Fatal("recent projects not cleared safely")
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "package keep" {
		t.Fatal("project content changed")
	}
}
