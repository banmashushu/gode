package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
	"gode/internal/voice"
)

type chatVoice struct {
	session string
	stop    chan struct{}
	cancel  context.CancelFunc
	status  voice.Status
}

func (a *App) cancelVoice() {
	if v := a.ai.voice; v != nil {
		a.ai.voice = nil
		v.cancel()
	}
}

func (a *App) startVoice() {
	if a.ai.voice != nil || a.ai.activeID == "" {
		return
	}
	run := a.ai.voiceRunner
	if run == nil {
		if a.win == nil || !voice.Supported {
			return
		}
		run = voice.Run
	}
	ctx, cancel := context.WithCancel(context.Background())
	v := &chatVoice{session: a.ai.activeID, stop: make(chan struct{}), cancel: cancel}
	a.ai.voice = v
	a.ai.popover = ""
	go func() {
		defer cancel()
		text, err := run(ctx, v.stop, func(status voice.Status) {
			a.postUI(func() {
				if a.ai.voice == v && status.Phase >= v.status.Phase {
					v.status = status
				}
			})
		})
		a.postUI(func() {
			if a.ai.voice != v {
				return
			}
			a.ai.voice = nil
			if a.ai.activeID != v.session || !a.ai.show || errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				a.notifyToast(a.tr("语音输入失败", "Voice input failed"), a.voiceError(err), "error")
				return
			}
			// Preserve text typed before or during recording. Never submit or
			// interpret a transcript as a slash command automatically.
			sep := ""
			if strings.TrimRightFunc(a.ai.input, unicode.IsSpace) == a.ai.input && a.ai.input != "" {
				sep = " "
			}
			a.appendComposerTextRaw(sep+text, ComposerEditUserInput)
			a.ai.focusComposerEnd = true
		})
	}()
}

func (a *App) voiceError(err error) string {
	switch {
	case errors.Is(err, voice.ErrMicrophone):
		return a.tr("请在系统设置 → 隐私与安全性 → 麦克风中允许 Gode。", "Allow Gode under System Settings → Privacy & Security → Microphone.")
	case errors.Is(err, voice.ErrSpeech):
		return a.tr("请在系统设置 → 隐私与安全性 → 语音识别中允许 Gode。", "Allow Gode under System Settings → Privacy & Security → Speech Recognition.")
	case errors.Is(err, voice.ErrDictationDisabled):
		return a.tr("系统听写服务未启用 (201)。请在系统设置 → 键盘中开启听写，或安装本机 Whisper。", "Dictation is disabled (201). Enable it under System Settings → Keyboard, or install local Whisper.")
	case errors.Is(err, voice.ErrService):
		return a.tr("本机语音服务连接中断，请检查听写设置或安装本机 Whisper。", "Local speech service disconnected. Check Dictation or install local Whisper.") + " " + err.Error()
	case errors.Is(err, voice.ErrFallback):
		return a.tr("离线转写失败，请检查 whisper-cli 和模型文件。", "Offline transcription failed. Check whisper-cli and the model file.")
	case errors.Is(err, voice.ErrOffline):
		return a.tr("当前语言的本机语音识别不可用，请检查系统听写语言和语言包。", "On-device recognition is unavailable. Check your dictation language and language pack.")
	case errors.Is(err, voice.ErrNoSpeech):
		return a.tr("未识别到语音，请重试。", "No speech recognized. Try again.")
	case errors.Is(err, voice.ErrAudio):
		return a.tr("录音失败，请检查麦克风和声音输入设置。", "Recording failed. Check your microphone and audio input.")
	case errors.Is(err, voice.ErrUnsupported):
		return a.tr("请从已打包的 Gode.app 打开语音输入。", "Use the packaged Gode.app for voice input.")
	case errors.Is(err, voice.ErrBusy):
		return a.tr("请先结束其他窗口的语音输入。", "Finish voice input in the other window first.")
	case errors.Is(err, context.DeadlineExceeded):
		return a.tr("语音转写超时，请重试。", "Transcription timed out. Try again.")
	default:
		return err.Error()
	}
}

func (a *App) voiceControls(c *ui.Context, p theme.Palette, v *chatVoice) {
	ui.Row(c.Key("ai-recording")).FillWidth().Height(30).Gap(6).AlignItems(ui.Center).Children(func() {
		msg := a.tr("准备录音…", "Preparing…")
		tint := p.Accent
		switch v.status.Phase {
		case voice.Recording:
			tint = p.Error
			msg = fmt.Sprintf("%02d:%02d", v.status.Seconds/60, v.status.Seconds%60)
			if a.ai.width >= 360 {
				msg = a.tr("录音中 ", "Recording ") + msg
			}
		case voice.Transcribing:
			msg = a.tr("本机转写中…", "Transcribing…")
		}
		theme.DrawIcon(c, theme.IconMicrophone, 15, tint)
		ui.Text(c, msg).TextColor(tint).FontSize(11).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if wincPillBtn(c, p, "ai-voice-cancel", a.tr("取消", "Cancel"), false) {
			a.cancelVoice()
		}
		if v.status.Phase == voice.Recording && wincPillBtn(c, p, "ai-voice-stop", a.tr("停止并转写", "Stop & transcribe"), true) {
			v.status.Phase = voice.Transcribing
			close(v.stop)
		}
	})
}
