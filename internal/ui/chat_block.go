package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/engine"
	"gode/internal/fsident"
	"gode/internal/git"
	"gode/internal/theme"
)

type chatBlockKind uint8

const (
	chatCopyOnly chatBlockKind = iota
	chatSource
	chatCommit
	chatPatch
	chatShell
)

// Only an explicit language can opt a fenced block into a write action.
// In particular, neither message prose nor the first line is a filename.
func chatBlockType(language string) chatBlockKind {
	lang := strings.ToLower(strings.TrimSpace(language))
	switch lang {
	case "", "code", "plaintext", "text", "txt", "log", "output", "console", "terminal":
		return chatCopyOnly
	case "gitcommit", "git-commit", "commit-message", "git-commit-message":
		return chatCommit
	case "diff", "patch", "udiff":
		return chatPatch
	case "bash", "shell", "sh":
		return chatShell
	}
	if src := editor.LanguageNamed(lang); src != nil && src.Name != "Shell" && src.Name != "Markdown" && src.Name != "Diff" {
		return chatSource
	}
	return chatCopyOnly
}

// chatBlockCopyPrefix marks a copied code block in copiedMsgKey. The code itself
// follows: blocks have no ID that is unique across messages.
const chatBlockCopyPrefix = "code:"

func (a *App) chatBlockCopyButton(c *ui.Context, p theme.Palette, b *markdown.CodeBlockView) {
	// Read the code only while some block shows the feedback, not every frame.
	copied := false
	if code, ok := strings.CutPrefix(a.ai.copiedMsgKey, chatBlockCopyPrefix); ok && c.Now().Before(a.ai.copiedMsgUntil) {
		copied = code == b.Code()
	}
	icon, label, fg := theme.IconCopy, a.tr("复制", "Copy"), p.TextMuted
	if copied {
		c.After(a.ai.copiedMsgUntil.Sub(c.Now()))
		icon, label, fg = theme.IconCheck, a.tr("已复制", "Copied"), p.Success
	}
	btn := ui.Row(c.Key("cb-copy")).Height(20).Padding(0, 6).Gap(3).AlignItems(ui.Center).
		Radius(4).Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(a.tr("复制代码", "Copy code"))
	if btn.Hovered() {
		btn.Background(p.Hover)
		if !copied {
			fg = p.Text
		}
	}
	btn.Children(func() {
		theme.DrawIcon(c, icon, 10, fg)
		ui.Text(c, label).FontSize(10.5).TextColor(fg).SingleLine()
	})
	if btn.Clicked() {
		code := b.Code()
		c.WriteClipboard(code)
		a.ai.copiedMsgKey = chatBlockCopyPrefix + code
		a.ai.copiedMsgUntil = c.Now().Add(1500 * time.Millisecond)
		a.statusMsg = a.tr("已复制代码块", "Copied code block")
		c.Invalidate()
	}
}

func (a *App) chatBlockAction(c *ui.Context, p theme.Palette, b *markdown.CodeBlockView) {
	kind := chatBlockType(b.Language)
	var icon theme.IconSpec
	var label string
	switch kind {
	case chatSource:
		icon, label = theme.IconCode, a.tr("预览改动", "Preview changes")
	case chatCommit:
		icon, label = theme.IconGit, a.tr("填入提交说明", "Fill commit message")
	case chatPatch:
		icon, label = theme.IconDiff, a.tr("查看差异", "View diff")
	case chatShell:
		icon, label = theme.IconTerm, a.tr("在终端运行", "Run in Terminal")
	default:
		return
	}
	btn := ui.ButtonBase(c.Key("cb-action-"+label)).Height(20).Padding(0, 6).Gap(3).AlignItems(ui.Center).Radius(4).Background(p.AIViolet.Alpha(.14)).Cursor(ui.CursorPointer)
	if btn.Hovered() {
		btn.Background(p.AIViolet.Alpha(.24))
	}
	btn.Children(func() {
		theme.DrawIcon(c, icon, 10, p.AIViolet)
		ui.Text(c, label).FontSize(10.5).Bold().TextColor(p.AIViolet).SingleLine()
	})
	if !btn.Clicked() {
		return
	}
	code := b.Code()
	switch kind {
	case chatShell:
		a.requestChatTerminalCommand(chatBlockShell(b.Language), code)
	case chatSource:
		a.applyMarkdownCodeToActiveEditor(code)
	case chatCommit:
		a.previewCommitMessage(code)
	case chatPatch:
		a.previewChatPatch(code)
	}
}

type chatBlockPreview struct {
	kind                   chatBlockKind
	session, code          string
	edits                  []chatBufferChange
	whole                  bool
	problem                string
	repo                   *git.Repo
	project, branch, draft string
}

type chatBufferChange struct {
	doc        *engine.Document
	path       string
	disk       os.FileInfo
	before     editor.Snapshot
	start, end int
	text       string
}

func (a *App) chatBlockWarning(text string) {
	a.notifyToast(a.tr("未应用改动", "No changes applied"), text, "warning")
}

func (a *App) chatBufferSnapshot(doc *engine.Document) (chatBufferChange, error) {
	meta := doc.Meta()
	if doc == nil || doc.ExternalReadOnly || meta.BinaryFile || meta.LargeFile {
		return chatBufferChange{}, errors.New(a.tr("请先打开可编辑的工作区文本文件。", "Open an editable text file in this workspace."))
	}
	if a.sourceLocked(doc.AbsPath) {
		return chatBufferChange{}, errors.New(a.tr("该文件由插件编辑器管理。请先切换到内置编辑器。", "This file is managed by a plugin editor. Switch to the built-in editor first."))
	}
	if err := a.eng.CheckWorkspaceFileWrite(doc.AbsPath); err != nil {
		return chatBufferChange{}, err
	}
	return chatBufferChange{doc: doc, path: doc.AbsPath, before: doc.Buffer.Snapshot()}, nil
}

// The original editor, selection and document revision stay fixed until the
// user confirms the preview. A full-file replacement is always explicit.
func (a *App) applyMarkdownCodeToActiveEditor(code string) {
	tab := a.tabs[a.editingFile()]
	if tab == nil || tab.doc == nil {
		a.chatBlockWarning(a.tr("请先打开目标文件。", "Open a target file first."))
		return
	}
	if a.warnExternalReadOnly(tab.doc) {
		return
	}
	st := tab.editor
	if a.editingSplit && a.splitOpen {
		st = a.splitEditor
	}
	if st == nil || strings.TrimSpace(code) == "" {
		a.chatBlockWarning(a.tr("没有可插入的代码。", "No code to insert."))
		return
	}
	edit, err := a.chatBufferSnapshot(tab.doc)
	if err != nil {
		a.chatBlockWarning(err.Error())
		return
	}
	sel := st.Selection()
	edit.start, edit.end = sel.Start(), sel.End()
	if edit.start < 0 || edit.end > edit.before.Len() {
		a.chatBlockWarning(a.tr("选区已变化，请重新选择。", "The selection changed. Select the target again."))
		return
	}
	code = strings.ReplaceAll(code, "\r\n", "\n")
	edit.text = code
	// Markdown includes the line break before the closing fence.
	if edit.end > edit.start && !strings.HasSuffix(edit.before.Slice(edit.start, edit.end), "\n") {
		edit.text = strings.TrimSuffix(code, "\n")
	}
	a.ai.blockPreview = &chatBlockPreview{kind: chatSource, session: a.ai.activeID, code: code, edits: []chatBufferChange{edit}}
}

func (a *App) previewCommitMessage(code string) {
	if !a.cfg.ModuleEnabled("git") || a.gitRepo == nil || !a.gitStatus.IsRepo {
		a.chatBlockWarning(a.tr("请先选择 Git 仓库。", "Select a Git repository first."))
		return
	}
	msg := strings.TrimSuffix(strings.ReplaceAll(code, "\r\n", "\n"), "\n")
	if strings.TrimSpace(msg) == "" {
		a.chatBlockWarning(a.tr("提交说明为空。", "Empty commit message."))
		return
	}
	a.ai.blockPreview = &chatBlockPreview{kind: chatCommit, session: a.ai.activeID, repo: a.gitRepo, project: a.gitTargetName(), branch: a.gitStatus.Branch, draft: a.gitCommitMsg, code: msg}
}

func (p *chatBlockPreview) change(i int) chatBufferChange {
	edit := p.edits[i]
	if p.kind == chatSource && p.whole {
		edit.start, edit.end, edit.text = 0, edit.before.Len(), p.code
	}
	return edit
}

func (a *App) confirmChatBlock(p *chatBlockPreview) {
	if p == nil || p != a.ai.blockPreview {
		return
	}
	a.ai.blockPreview = nil
	stale := func() {
		a.chatBlockWarning(a.tr("目标、内容或对话已改变，请重新预览。", "The target, contents or conversation changed. Preview again."))
	}
	if p.problem != "" || p.session != a.ai.activeID || a.ai.popover == "schedules" {
		stale()
		return
	}
	if p.kind == chatCommit {
		if p.repo != a.gitRepo || p.branch != a.gitStatus.Branch || p.draft != a.gitCommitMsg || !a.gitStatus.IsRepo || !a.cfg.ModuleEnabled("git") {
			stale()
			return
		}
		a.gitCommitMsg = p.code
		a.focusSidebar(sidebarGit)
		a.statusMsg = a.tr("已填入提交草稿，尚未提交。", "Commit message filled. Nothing committed.")
		return
	}
	if len(p.edits) == 0 {
		return
	}
	paths := make([]string, 0, len(p.edits))
	for _, edit := range p.edits {
		if edit.path != edit.doc.AbsPath || edit.doc.Buffer.Version() != edit.before.Version() || edit.doc.ExternalReadOnly || a.eng.CheckWorkspaceFileWrite(edit.path) != nil {
			stale()
			return
		}
		if p.kind == chatSource && a.editingFile() != edit.path {
			stale()
			return
		}
		if edit.disk != nil {
			now, err := a.chatPatchTarget(edit.path)
			if err != nil || !os.SameFile(now, edit.disk) || now.Size() != edit.disk.Size() || !now.ModTime().Equal(edit.disk.ModTime()) {
				stale()
				return
			}
		}
		paths = append(paths, edit.path)
		if tab := a.tabs[edit.path]; tab == nil || tab.doc != edit.doc || tab.surface != nil {
			stale()
			return
		}
	}
	if p.kind == chatSource {
		edit := p.change(0)
		if edit.before.Slice(edit.start, edit.end) == edit.text {
			a.statusMsg = a.tr("内容相同，没有改动。", "Already identical. No changes made.")
			return
		}
	}
	// Check the whole write set before editing even the first buffer.
	if err := a.eng.CaptureChatEdit(paths...); err != nil {
		a.chatBlockWarning(err.Error())
		return
	}
	// Opening a clean tab can launch its default plugin editor. Apply the
	// confirmed edits first so the tab stays in source review.
	for i := range p.edits {
		edit := p.change(i)
		edit.doc.Buffer.Edit(editor.Edit{Start: edit.start, End: edit.end, Text: edit.text})
		a.eng.MarkAgentEditedForSession(edit.path, p.session)
		a.scheduleLSPSync(edit.doc)
	}
	if p.kind == chatPatch {
		for _, path := range paths {
			if !containsString(a.openOrder, path) {
				a.openOrder = append(a.openOrder, path)
			}
		}
		if !containsString(paths, a.editingFile()) {
			a.openFileTab(paths[0])
		} else {
			a.syncLSPHotTabs()
		}
	}
	a.notifyToast(a.tr("已应用到缓冲区待审阅", "Applied to Buffer for Review"), a.tr("可在编辑区逐块接受或撤销。", "Review each hunk in the editor."), "info")
}

func chatPreviewText(c *ui.Context, p theme.Palette, label, text string, col ui.Color) {
	ui.Text(c, label).FontSize(11).TextColor(col).Bold()
	ui.Column(c).FillWidth().Radius(5).Padding(9).Background(col.Alpha(.08)).Children(func() {
		ui.Text(c, text).FillWidth().Font("monospace").FontSize(12).Wrap().Selectable().TextColor(p.Text)
	})
}

func (a *App) chatBlockDialog(c *ui.Context, p theme.Palette) {
	preview := a.ai.blockPreview
	w, h := a.viewportSize(c)
	open, confirm := true, false
	title, action := a.tr("预览改动", "Preview changes"), a.tr("确认插入", "Insert at cursor")
	switch preview.kind {
	case chatCommit:
		title, action = a.tr("确认 Git 提交草稿", "Confirm Git draft"), a.tr("填入草稿", "Fill draft")
		if preview.draft != "" {
			action = a.tr("替换草稿", "Replace draft")
		}
	case chatPatch:
		title, action = a.tr("查看差异", "View diff"), a.tr("应用补丁", "Apply patch")
	case chatSource:
		if preview.whole {
			action = a.tr("确认替换整个文件", "Replace entire file")
		} else if preview.edits[0].start != preview.edits[0].end {
			action = a.tr("确认替换选区", "Replace selection")
		}
	}
	wincDialog(c, p, &open, min(640, w-32), 0, true, func() {
		ui.Column(c.Key("chat-block-preview")).FillWidth().Padding(16).Gap(11).Children(func() {
			ui.Text(c, title).Bold().FontSize(14).TextColor(p.Text)
			ui.Scroll(c.Key("chat-block-body")).FillWidth().MaxHeight(max(100, h-195)).Children(func() {
				ui.Column(c).FillWidth().Gap(7).Children(func() {
					switch preview.kind {
					case chatCommit:
						ui.Text(c, preview.project+" · "+preview.branch).Bold().FontSize(13).TextColor(p.Text).FillWidth().Wrap()
						ui.Text(c, preview.repo.Root()).FillWidth().Wrap().FontSize(11.5).TextColor(p.TextMuted)
						if preview.draft != "" {
							chatPreviewText(c, p, a.tr("当前草稿", "Current draft"), preview.draft, p.Warning)
						}
						chatPreviewText(c, p, a.tr("新提交说明", "New message"), preview.code, p.AIViolet)
						ui.Text(c, a.tr("只填入 Git 提交框，不暂存、不提交。", "Only the Git draft changes. No files will be staged or committed.")).FontSize(11.5).FillWidth().Wrap().TextColor(p.TextMuted)
					case chatSource:
						e := preview.change(0)
						start, end := e.before.Pos(e.start), e.before.Pos(e.end)
						ui.Text(c, a.eng.VirtualRelPath(e.path)).Bold().FontSize(12).TextColor(p.Text).FillWidth().Wrap()
						ui.Textf(c, a.tr("第 %d 行 %d 列 至 第 %d 行 %d 列", "Line %d, column %d to line %d, column %d"), start.Line+1, start.Col+1, end.Line+1, end.Col+1).FontSize(11.5).TextColor(p.TextMuted)
						if e.start != e.end {
							chatPreviewText(c, p, a.tr("将替换的内容", "To be replaced"), e.before.Slice(e.start, e.end), p.GitDel)
						}
						chatPreviewText(c, p, a.tr("新内容", "New content"), e.text, p.GitAdd)
						ui.Text(c, a.tr("确认后写入编辑器，可在当前对话逐块审阅。", "Changes go to the editor for review in this chat.")).FillWidth().Wrap().FontSize(11.5).TextColor(p.TextMuted)
					case chatPatch:
						if preview.problem != "" {
							ui.Text(c, preview.problem).FontSize(12).TextColor(p.Warning).Wrap().FillWidth()
						}
						for _, e := range preview.edits {
							ui.Text(c, a.eng.VirtualRelPath(e.path)).FontSize(12).Bold().TextColor(p.Text).FillWidth().Wrap()
						}
						commandCode(c, p, preview.code)
					}
				})
			})
			if preview.kind == chatSource && preview.edits[0].before.Len() > 0 {
				if chatActionCheck(c, p, "chat-replace-entire", preview.whole, a.tr("替换整个文件", "Replace entire file")) {
					preview.whole = !preview.whole
				}
			}
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				if wincPillBtn(c, p, "cb-cancel", a.tr("取消", "Cancel"), false) {
					open = false
				}
				if preview.problem == "" {
					if preview.whole || preview.draft != "" {
						confirm = wincDangerBtn(c, p, "cb-confirm", action)
					} else {
						confirm = wincPillBtn(c, p, "cb-confirm", action, true)
					}
				}
			})
		})
	})
	if !open {
		a.ai.blockPreview = nil
	} else if confirm {
		a.confirmChatBlock(preview)
	}
}

// Resolve the workspace root separately (it may itself be a symlink).
// An alias anywhere below it could redirect a displayed patch elsewhere.
func (a *App) chatPatchTarget(path string) (os.FileInfo, error) {
	root, rel, ok := a.eng.RootForAbsPath(path)
	if !ok || rel == "" || a.eng.CheckWorkspaceFileWrite(path) != nil {
		return nil, errChatPatch
	}
	dir, err := filepath.EvalSymlinks(root.Dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != filepath.Join(dir, filepath.FromSlash(rel)) {
		return nil, errChatPatch
	}
	info, err := fsident.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errChatPatch
	}
	return info, nil
}

func (a *App) previewChatPatch(code string) {
	preview := &chatBlockPreview{kind: chatPatch, session: a.ai.activeID, code: code}
	a.ai.blockPreview = preview
	files, err := parseChatPatch(code)
	if err != nil {
		preview.problem = a.tr("仅支持已有文本文件的标准统一差异。", "Only unified diffs for existing text files are supported.")
		return
	}
	for _, file := range files {
		abs := filepath.Join(a.activeProjectRoot(), filepath.FromSlash(file.path))
		if a.eng.IsMultiRoot() {
			if _, ok := a.eng.IsWorkspaceRootRel(strings.SplitN(file.path, "/", 2)[0]); ok {
				abs = a.resolveTreeAbsPath(file.path)
			}
		}
		info, statErr := a.chatPatchTarget(abs)
		if statErr != nil {
			preview.problem = a.tr("无法确认工作区内的补丁目标文件。", "Could not verify a patch target in the workspace.")
			return
		}
		for _, prior := range preview.edits {
			if os.SameFile(prior.disk, info) {
				preview.problem = a.tr("补丁重复指向同一个文件。", "More than one patch targets the same file.")
				return
			}
		}
		tab, err := a.ensureTabDeferredLSP(abs)
		if err != nil {
			preview.problem = err.Error()
			return
		}
		edit, err := a.chatBufferSnapshot(tab.doc)
		if err != nil {
			preview.problem = err.Error()
			return
		}
		edit.disk = info
		edit.text, err = file.apply(edit.before.String())
		if err != nil {
			preview.problem = a.tr("补丁与当前文件内容不匹配，未应用。", "Patch does not match the current buffer.")
			return
		}
		edit.end = edit.before.Len()
		preview.edits = append(preview.edits, edit)
	}
}

func chatActionCheck(c *ui.Context, p theme.Palette, key string, checked bool, label string) bool {
	clicked := false
	row := ui.Row(c.Key(key)).Gap(6).FillWidth().Padding(3, 0).AlignItems(ui.Center).Cursor(ui.CursorPointer)
	row.Children(func() {
		clicked = wincMicroCheckbox(c, p, key+"-box", checked, "")
		ui.Text(c, label).FontSize(12).TextColor(p.Text).Wrap().MinWidth(0).Grow(1)
	})
	return clicked || row.Clicked()
}
