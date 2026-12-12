package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/theme"
)

type inlineAIState struct {
	open      bool
	absPath   string
	relPath   string
	startLine int // 1-based inclusive
	endLine   int // 1-based inclusive
	startOff  int
	endOff    int
	origCode  string
	input     string
	running   bool
	errMsg    string
	seq       uint64
	cancel    context.CancelFunc
}

type fimGhostState struct {
	active     bool
	absPath    string
	offset     int
	bufVer     uint64
	text       string
	running    bool
	seq        uint64
	timer      *time.Timer
	cancel     context.CancelFunc
	httpClient *http.Client // optional test override
}

// -----------------------------------------------------------------------------
// Editor Inline AI Edit (⌥⌘K)
// -----------------------------------------------------------------------------

func (a *App) openInlineAIEdit(c *ui.Context) {
	tab := a.currentTab()
	if tab == nil || tab.doc == nil {
		a.statusMsg = a.tr("请先打开一个代码文件", "Open a code file first")
		return
	}
	if tab.doc.BinaryFile {
		a.statusMsg = a.tr("二进制文件不支持 AI 内联编辑", "Inline AI Edit is not available for binary files")
		return
	}
	if a.warnExternalReadOnly(tab.doc) {
		return
	}
	if a.inlineAI.cancel != nil {
		a.inlineAI.cancel()
		a.inlineAI.cancel = nil
	}
	a.clearFIMGhost()

	buf := tab.doc.Buffer
	fullText := buf.String()
	sel := tab.editor.Selection()
	startOff, endOff := sel.Start(), sel.End()
	if sel.Empty() {
		pos := tab.editor.CursorPos()
		startOff = buf.Offset(editor.Pos{Line: pos.Line, Col: 0})
		endOff = buf.Offset(editor.Pos{Line: pos.Line, Col: 1 << 20})
	}
	if startOff < 0 {
		startOff = 0
	}
	if endOff > len(fullText) {
		endOff = len(fullText)
	}
	if endOff < startOff {
		endOff = startOff
	}
	startLine := buf.Pos(startOff).Line + 1
	endLine := buf.Pos(endOff).Line + 1
	if endLine < startLine {
		endLine = startLine
	}

	a.inlineAI = inlineAIState{
		open:      true,
		absPath:   tab.doc.AbsPath,
		relPath:   tab.doc.RelPath,
		startLine: startLine,
		endLine:   endLine,
		startOff:  startOff,
		endOff:    endOff,
		origCode:  fullText[startOff:endOff],
	}
	a.findBarOpen = false
	a.statusMsg = fmt.Sprintf(a.tr("AI 内联编辑 %s L%d-%d", "Inline AI Edit %s L%d-%d"), filepath.Base(tab.doc.RelPath), startLine, endLine)
}

func (a *App) closeInlineAIEdit() {
	if a.inlineAI.cancel != nil {
		a.inlineAI.cancel()
		a.inlineAI.cancel = nil
	}
	abs := a.inlineAI.absPath
	a.inlineAI.open = false
	a.inlineAI.running = false
	a.inlineAI.errMsg = ""
	if abs != "" {
		a.pendingFocusEditorAbs = abs
	}
}

func (a *App) activeUtilityAIBackendID() string {
	if a.ai.mgr == nil {
		a.initAI()
	}
	if a.ai.activeID != "" {
		if snap, _, _, ok := a.ai.mgr.SnapshotSession(a.ai.activeID); ok && snap.BackendID != "" {
			if a.ai.mgr.Backend(snap.BackendID) != nil {
				return snap.BackendID
			}
		}
	}
	if id := a.cfg.AI.EffectiveBackend(); id != "" && a.ai.mgr.Backend(id) != nil {
		return id
	}
	return ""
}

func (a *App) submitInlineAIEdit() {
	if !a.inlineAI.open || a.inlineAI.running {
		return
	}
	instruction := strings.TrimSpace(a.inlineAI.input)
	if instruction == "" {
		a.inlineAI.errMsg = a.tr("请输入修改要求，例如“补全错误处理”或“优化性能”", "Enter an edit instruction first")
		return
	}
	tab, ok := a.tabs[a.inlineAI.absPath]
	if !ok || tab == nil || tab.doc == nil {
		a.closeInlineAIEdit()
		return
	}
	if a.warnExternalReadOnly(tab.doc) {
		a.closeInlineAIEdit()
		return
	}
	if a.ai.mgr == nil {
		a.initAI()
	}

	doc := tab.doc
	fullText := doc.Buffer.String()
	startOff := a.inlineAI.startOff
	endOff := a.inlineAI.endOff
	if startOff > len(fullText) {
		startOff = len(fullText)
	}
	if endOff > len(fullText) {
		endOff = len(fullText)
	}
	if endOff < startOff {
		endOff = startOff
	}
	selectedCode := fullText[startOff:endOff]
	prefix := fullText[:startOff]
	suffix := fullText[endOff:]

	var roots []engine.WorkspaceRoot
	primaryRoot := ""
	if a.eng != nil {
		roots = a.eng.WorkspaceRoots()
		primaryRoot = a.eng.RootDir()
	}

	req := ai.InlineEditRequest{
		FilePath:       doc.RelPath,
		Language:       strings.TrimPrefix(filepath.Ext(doc.RelPath), "."),
		SelectedCode:   selectedCode,
		Prefix:         prefix,
		Suffix:         suffix,
		Instruction:    instruction,
		StartLine:      a.inlineAI.startLine,
		EndLine:        a.inlineAI.endLine,
		PrimaryRoot:    primaryRoot,
		WorkspaceRoots: roots,
	}
	backendID := a.activeUtilityAIBackendID()
	mgr := a.ai.mgr

	if a.inlineAI.cancel != nil {
		a.inlineAI.cancel()
		a.inlineAI.cancel = nil
	}
	a.inlineAI.seq++
	reqSeq := a.inlineAI.seq
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	a.inlineAI.cancel = cancel
	a.inlineAI.running = true
	a.inlineAI.errMsg = ""

	applyResult := func(replacement string, err error) {
		if a.inlineAI.seq != reqSeq {
			return
		}
		a.inlineAI.running = false
		a.inlineAI.cancel = nil
		if err != nil {
			if !errors.Is(ctx.Err(), context.Canceled) {
				a.inlineAI.errMsg = err.Error()
			}
			return
		}
		curText := doc.Buffer.String()
		sOff, eOff := startOff, endOff
		if sOff > len(curText) || eOff > len(curText) || eOff < sOff || curText[sOff:eOff] != selectedCode {
			a.inlineAI.errMsg = a.tr("选区代码在生成期间已发生变动，请重新触发内联编辑", "Target range changed while generating; please retry")
			return
		}
		if a.warnExternalReadOnly(doc) {
			a.inlineAI.open = false
			return
		}
		// Preserve Pre-Turn Checkpoint snapshot so the user can review hunks inline with ✓ / ✕!
		if a.eng != nil {
			a.eng.CapturePreEditSnapshot(doc.AbsPath)
		}
		doc.Buffer.Edit(editor.Edit{Start: sOff, End: eOff, Text: replacement})
		if a.eng != nil {
			a.eng.MarkAgentEdited(doc.AbsPath)
		}
		a.scheduleLSPSync(doc)
		a.inlineAI.open = false
		a.inlineAI.input = ""
		a.inlineAI.errMsg = ""
		a.pendingFocusEditorAbs = doc.AbsPath
		a.notifyToast(
			a.tr("AI 内联编辑已应用", "Inline AI Edit Applied"),
			fmt.Sprintf("%s · %s", doc.RelPath, a.tr("可逐块 ✓ 接受或 ✕ 撤销", "Review hunks inline with ✓ / ✕")),
			"success",
		)
	}

	if a.win == nil {
		defer cancel()
		out, err := ai.RequestInlineEdit(ctx, mgr, backendID, req)
		applyResult(out, err)
		return
	}
	win := a.win
	go func() {
		defer cancel()
		out, err := ai.RequestInlineEdit(ctx, mgr, backendID, req)
		win.Update(func() {
			if a.inlineAI.seq != reqSeq || !a.inlineAI.open || a.inlineAI.absPath != doc.AbsPath {
				return
			}
			applyResult(out, err)
		})
	}()
}

func (a *App) inlineAIEditBar(c *ui.Context, p theme.Palette, tab *editorTab) {
	if !a.inlineAI.open || tab == nil || tab.doc == nil || a.inlineAI.absPath != tab.doc.AbsPath {
		return
	}
	if c.Shortcut(0, ui.KeyEscape) {
		a.closeInlineAIEdit()
		return
	}

	ui.Column(c.Key("inline-ai-bar")).Absolute().Top(12).Left(32).Right(32).MaxWidth(580).
		Radius(theme.RadiusPopup).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.96), Clarity: 0.25}).
		BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.45)).
		Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, 0.28)).Padding(9, 10).Gap(7).Children(func() {
		// Header row
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if a.inlineAI.running {
				loading.Arc(c, loading.Options{Size: 12, Color: p.AIViolet})
			} else {
				theme.DrawIcon(c, theme.IconAI, 12.5, p.AIViolet)
			}
			ui.Text(c, a.tr("AI 内联编辑", "Inline AI Edit")).FontSize(11.5).Bold().TextColor(p.Text)
			ui.Row(c).Height(17).Padding(0, 6).Center().Radius(4).Background(p.AIViolet.Alpha(0.14)).Children(func() {
				ui.Textf(c, "L%d-%d", a.inlineAI.startLine, a.inlineAI.endLine).
					FontSize(10).Bold().TextColor(p.AIViolet).SingleLine()
			})
			ui.Text(c, filepath.Base(a.inlineAI.relPath)).FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if wincIconBtn(c, p, "inline-ai-close", theme.IconClose, 20, false, false, a.tr("关闭 (Esc)", "Close (Esc)")) {
				a.closeInlineAIEdit()
			}
		})

		// Prompt input + Submit/Stop
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			inp := ui.TextInput(c.Key("inline-ai-input"), &a.inlineAI.input).Grow(1).AutoFocus().
				Placeholder(a.tr("描述要做的改动，回车生成并进入逐块审阅…", "Describe the edit, Enter to generate & review hunks…"))
			if !a.inlineAI.running && (inp.Submitted() || (inp.Focused() && c.Shortcut(ui.Cmd, ui.KeyEnter))) {
				a.submitInlineAIEdit()
			}
			if a.inlineAI.running {
				stopBtn := ui.Row(c.Key("inline-ai-stop")).Height(26).Padding(0, 10).Gap(4).Center().
					Radius(theme.RadiusRow).Background(p.Error.Alpha(0.16)).BorderWidth(1).BorderColor(p.Error.Alpha(0.45)).Cursor(ui.CursorPointer)
				if stopBtn.Hovered() {
					stopBtn.Background(p.Error.Alpha(0.28))
				}
				stopBtn.Children(func() {
					theme.DrawIcon(c, theme.IconStop, 9.5, p.Error)
					ui.Text(c, a.tr("停止", "Stop")).FontSize(11).Bold().TextColor(p.Error).SingleLine()
				})
				if stopBtn.Clicked() {
					a.inlineAI.seq++
					if a.inlineAI.cancel != nil {
						a.inlineAI.cancel()
						a.inlineAI.cancel = nil
					}
					a.inlineAI.running = false
				}
			} else {
				goBtn := ui.Row(c.Key("inline-ai-submit")).Height(26).Padding(0, 11).Center().
					Radius(theme.RadiusRow).Background(p.AIViolet).Cursor(ui.CursorPointer)
				if goBtn.Hovered() {
					goBtn.Background(p.AIViolet.Alpha(0.86))
				}
				goBtn.Children(func() {
					ui.Text(c, a.tr("生成", "Generate")).FontSize(11).Bold().TextColor(p.OnAccent).SingleLine()
				})
				if goBtn.Clicked() {
					a.submitInlineAIEdit()
				}
			}
		})

		// Quick instruction chips
		if !a.inlineAI.running {
			presets := []struct {
				label  string
				prompt string
			}{
				{a.tr("优化代码", "Refactor"), a.tr("重构并优化这段代码的可读性与性能，保持原有行为不变。", "Refactor this code for clarity and performance while preserving behavior.")},
				{a.tr("补全错误处理", "Handle Errors"), a.tr("补全边界条件检查与规范的错误处理。", "Add proper error handling and edge-case checks.")},
				{a.tr("添加注释", "Add Comments"), a.tr("为这段代码补充简洁清晰的文档注释与关键逻辑说明。", "Add concise doc comments and explain key steps.")},
				{a.tr("修复 Bug", "Fix Bugs"), a.tr("检查这段代码中的潜在 Bug 或并发问题并修复。", "Find and fix any potential bugs or concurrency issues in this code.")},
			}
			ui.Row(c).FillWidth().Wrap().Gap(4).AlignItems(ui.Center).Children(func() {
				for idx, q := range presets {
					item := q
					chip := ui.Row(c.Key(fmt.Sprintf("inline-ai-q-%d", idx))).Height(20).Padding(0, 7).Center().
						Radius(10).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
					if chip.Hovered() {
						chip.Background(p.AIViolet.Alpha(0.16)).BorderColor(p.AIViolet.Alpha(0.40))
					}
					chip.Children(func() {
						ui.Text(c, item.label).FontSize(10).TextColor(p.TextMuted).SingleLine()
					})
					if chip.Clicked() {
						a.inlineAI.input = item.prompt
						a.submitInlineAIEdit()
					}
				}
			})
		}

		if a.inlineAI.errMsg != "" {
			ui.Text(c, a.inlineAI.errMsg).FontSize(10.5).TextColor(p.Error).Wrap()
		}
	})
}

// -----------------------------------------------------------------------------
// Editor FIM Ghost Code Completion (Opt-in, Debounced 600ms, Tab Accept / Esc Dismiss)
// -----------------------------------------------------------------------------

func (a *App) fimPreset() (config.AIProviderPreset, bool) {
	if len(a.cfg.AI.Presets) == 0 {
		return config.AIProviderPreset{}, false
	}
	want := strings.TrimSpace(a.cfg.AI.FIMPresetID)
	if want != "" {
		for _, pr := range a.cfg.AI.Presets {
			if pr.ID == want {
				return pr, true
			}
		}
	}
	return a.cfg.AI.Presets[0], true
}

func (a *App) clearFIMGhost() {
	if a.fim.timer != nil {
		a.fim.timer.Stop()
		a.fim.timer = nil
	}
	if a.fim.cancel != nil {
		a.fim.cancel()
		a.fim.cancel = nil
	}
	a.fim.active = false
	a.fim.text = ""
	a.fim.running = false
}

func (a *App) hasActiveFIMGhost(tab *editorTab) bool {
	if !a.fim.active || a.fim.text == "" || tab == nil || tab.doc == nil || tab.editor == nil {
		return false
	}
	if a.fim.absPath != tab.doc.AbsPath {
		return false
	}
	if tab.doc.Buffer.Version() != a.fim.bufVer {
		return false
	}
	if !tab.editor.Selection().Empty() || tab.editor.Cursor() != a.fim.offset {
		return false
	}
	return true
}

func (a *App) activeFIMGhostInlay(tab *editorTab) *editor.Inlay {
	if !a.hasActiveFIMGhost(tab) {
		return nil
	}
	lines := strings.Split(a.fim.text, "\n")
	disp := lines[0]
	if len(lines) > 1 {
		if strings.TrimSpace(disp) == "" {
			disp = strings.TrimSpace(lines[1])
		}
		disp = fmt.Sprintf(a.tr("%s  (+%d 行 · Tab)", "%s  (+%d lines · Tab)"), disp, len(lines)-1)
	}
	if disp == "" {
		return nil
	}
	return &editor.Inlay{
		Offset:   a.fim.offset,
		Text:     disp,
		Trailing: true,
		Ellipsis: "…",
	}
}

func (a *App) acceptFIMGhostCompletion(tab *editorTab) bool {
	if !a.hasActiveFIMGhost(tab) {
		return false
	}
	off := a.fim.offset
	text := a.fim.text
	a.clearFIMGhost()

	doc := tab.doc
	if a.warnExternalReadOnly(doc) {
		return false
	}
	if off < 0 {
		off = 0
	}
	if off > doc.Buffer.Len() {
		off = doc.Buffer.Len()
	}
	doc.Buffer.Edit(editor.Edit{Start: off, End: off, Text: text})
	newOff := off + len(text)
	if newOff > doc.Buffer.Len() {
		newOff = doc.Buffer.Len()
	}
	tab.editor.GoTo(doc.Buffer.Pos(newOff))
	a.scheduleLSPSync(doc)
	a.statusMsg = a.tr("已采纳 AI 幽灵补全", "Accepted AI ghost completion")
	return true
}

func (a *App) scheduleAIFIM(tab *editorTab) {
	if !a.cfg.AI.FIMEnabled || a.win == nil || tab == nil || tab.doc == nil || tab.editor == nil {
		return
	}
	inlineHere := a.inlineAI.open && a.inlineAI.absPath == tab.doc.AbsPath
	if tab.doc.BinaryFile || tab.doc.LargeFile || tab.doc.ExternalReadOnly || inlineHere || tab.compOpen {
		return
	}
	if _, ok := a.fimPreset(); !ok {
		return
	}
	if a.fim.timer != nil {
		a.fim.timer.Stop()
		a.fim.timer = nil
	}
	if a.fim.cancel != nil {
		a.fim.cancel()
		a.fim.cancel = nil
	}
	a.fim.seq++
	seq := a.fim.seq
	abs := tab.doc.AbsPath
	a.fim.timer = time.AfterFunc(600*time.Millisecond, func() {
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.fim.seq != seq || !a.cfg.AI.FIMEnabled || a.inlineAI.open {
				return
			}
			curTab := a.currentTab()
			if curTab == nil || curTab.doc == nil || curTab.doc.AbsPath != abs || curTab.compOpen {
				return
			}
			a.triggerAIFIMNow(curTab)
		})
	})
}

func (a *App) triggerAIFIMNow(tab *editorTab) {
	if !a.cfg.AI.FIMEnabled || tab == nil || tab.doc == nil || tab.editor == nil {
		return
	}
	preset, ok := a.fimPreset()
	if !ok {
		return
	}
	if !tab.editor.Selection().Empty() {
		return
	}
	fullText := tab.doc.Buffer.String()
	off := tab.editor.Cursor()
	if off < 0 || off > len(fullText) {
		return
	}
	ver := tab.doc.Buffer.Version()
	abs := tab.doc.AbsPath
	req := ai.FIMRequest{
		FilePath: tab.doc.RelPath,
		Language: strings.TrimPrefix(filepath.Ext(tab.doc.RelPath), "."),
		Prefix:   fullText[:off],
		Suffix:   fullText[off:],
	}

	if a.fim.cancel != nil {
		a.fim.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	a.fim.cancel = cancel
	a.fim.running = true
	a.fim.seq++
	seq := a.fim.seq
	cli := a.fim.httpClient

	applyFIM := func(completion string, err error) {
		if a.fim.seq != seq {
			return
		}
		a.fim.running = false
		a.fim.cancel = nil
		if err != nil || strings.TrimSpace(completion) == "" {
			return
		}
		curTab, ok := a.tabs[abs]
		if !ok || curTab == nil || curTab.doc == nil || curTab.doc.Buffer.Version() != ver || curTab.editor.Cursor() != off {
			return
		}
		a.fim.active = true
		a.fim.absPath = abs
		a.fim.offset = off
		a.fim.bufVer = ver
		a.fim.text = completion
	}

	if a.win == nil {
		defer cancel()
		out, err := ai.RequestFIMCompletionWithClient(ctx, preset, req, cli)
		applyFIM(out, err)
		return
	}
	win := a.win
	go func() {
		defer cancel()
		out, err := ai.RequestFIMCompletionWithClient(ctx, preset, req, cli)
		win.Update(func() {
			applyFIM(out, err)
		})
	}()
}

func (a *App) fimGhostHintPill(c *ui.Context, p theme.Palette, tab *editorTab) {
	inlineHere := a.inlineAI.open && tab != nil && tab.doc != nil && a.inlineAI.absPath == tab.doc.AbsPath
	if a.findBarOpen || inlineHere {
		return
	}
	ui.Row(c.Key("fim-ghost-hint")).Absolute().Top(10).Right(14).Height(24).Padding(0, 8).Gap(6).
		AlignItems(ui.Center).Radius(12).Material(glass.Glass{Tint: p.PopupBg.Alpha(0.92), Clarity: 0.25}).
		BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.40)).Shadow(0, 4, 14, 0, ui.RGBA(0, 0, 0, 0.20)).Children(func() {
		theme.DrawIcon(c, theme.IconAI, 10.5, p.AIViolet)
		ui.Text(c, a.tr("AI 补全 · Tab 采纳 · Esc 取消", "AI Ghost · Tab Accept · Esc Dismiss")).
			FontSize(10).TextColor(p.TextMuted).SingleLine()
		accBtn := ui.Row(c.Key("fim-ghost-accept")).Height(17).Padding(0, 6).Center().Radius(4).
			Background(p.AIViolet.Alpha(0.18)).Cursor(ui.CursorPointer)
		if accBtn.Hovered() {
			accBtn.Background(p.AIViolet.Alpha(0.30))
		}
		accBtn.Children(func() {
			ui.Text(c, a.tr("采纳", "Accept")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
		})
		if accBtn.Clicked() {
			a.acceptFIMGhostCompletion(tab)
		}
	})
}
