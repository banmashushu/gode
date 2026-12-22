package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gogen"
	"gode/internal/theme"
)

func inspectStructFieldHasTag(src []byte, offset int) bool {
	if _, ok := gogen.InspectStructFieldRename(src, offset, "RenamedPreview"); ok {
		return true
	}
	_, ok := gogen.InspectStructFieldRename(src, offset, "RenamedPreviewAlt")
	return ok
}

// lineColToByteOffset converts a 1-based (line, utf16-col) location (matching
// engine.LocationInfo) into a clamped UTF-8 byte offset within src.
func lineColToByteOffset(src []byte, line1, col1 int) int {
	if len(src) == 0 {
		return 0
	}
	targetLine := line1 - 1
	if targetLine < 0 {
		targetLine = 0
	}
	lineStart := 0
	curLine := 0
	for curLine < targetLine && lineStart < len(src) {
		if src[lineStart] == '\n' {
			curLine++
		}
		lineStart++
	}
	if lineStart >= len(src) {
		return len(src)
	}
	lineEnd := lineStart
	for lineEnd < len(src) && src[lineEnd] != '\n' {
		lineEnd++
	}
	targetUTF16 := col1 - 1
	if targetUTF16 <= 0 {
		return lineStart
	}
	off := lineStart
	utf16Col := 0
	for off < lineEnd && utf16Col < targetUTF16 {
		r, sz := utf8.DecodeRune(src[off:lineEnd])
		if sz <= 0 {
			break
		}
		if r >= 0x10000 {
			utf16Col += 2
		} else {
			utf16Col++
		}
		off += sz
	}
	return off
}

func byteOffsetLine0(src []byte, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(src) {
		offset = len(src)
	}
	line := 0
	for i := 0; i < offset; i++ {
		if src[i] == '\n' {
			line++
		}
	}
	return line
}

func (a *App) renameTagSource() ([]byte, int, string) {
	if a.renameDoc == nil {
		return nil, 0, ""
	}
	targetAbs := strings.TrimSpace(a.renameTagTargetAbs)
	targetOff := a.renameTagTargetOffset
	if targetAbs == "" {
		targetAbs = filepath.Clean(a.renameDoc.AbsPath)
		targetOff = a.renameOffset
	} else {
		targetAbs = filepath.Clean(targetAbs)
	}
	if tab, ok := a.tabs[targetAbs]; ok && tab != nil && tab.doc != nil && tab.doc.Buffer != nil {
		return []byte(tab.doc.Buffer.String()), targetOff, targetAbs
	}
	if a.renameDoc.Buffer != nil && filepath.Clean(a.renameDoc.AbsPath) == targetAbs {
		return []byte(a.renameDoc.Buffer.String()), targetOff, targetAbs
	}
	if len(a.renameTagTargetSrc) > 0 {
		return a.renameTagTargetSrc, targetOff, targetAbs
	}
	return nil, 0, targetAbs
}

type resolvedRenameDeclCandidate struct {
	absPath  string
	line     int
	col      int
	diskSrc  []byte
	hasBytes bool
}

func (a *App) applyResolvedRenameTagTarget(doc *engine.Document, seq uint64, cands []resolvedRenameDeclCandidate) {
	if seq != a.renameSeq || !a.renameOpen || a.renameDoc != doc || a.renameHasStructTag {
		return
	}
	for _, cand := range cands {
		var targetSrc []byte
		if tab, ok := a.tabs[cand.absPath]; ok && tab != nil && tab.doc != nil && tab.doc.Buffer != nil {
			if tab.doc.ExternalReadOnly {
				continue
			}
			targetSrc = []byte(tab.doc.Buffer.String())
		} else if cand.hasBytes {
			targetSrc = cand.diskSrc
		}
		if len(targetSrc) == 0 {
			continue
		}
		declOff := lineColToByteOffset(targetSrc, cand.line, cand.col)
		if inspectStructFieldHasTag(targetSrc, declOff) {
			a.renameHasStructTag = true
			a.renameSyncTags = true
			a.renameTagTargetAbs = cand.absPath
			a.renameTagTargetOffset = declOff
			a.renameTagTargetSrc = targetSrc
			return
		}
	}
}

func resolveRenameDeclCandidates(ctx context.Context, eng *engine.Engine, doc *engine.Document, offset int) []resolvedRenameDeclCandidate {
	if eng == nil || doc == nil {
		return nil
	}
	locs, err := eng.DefinitionAtOffset(ctx, doc, offset)
	if err != nil || len(locs) == 0 {
		return nil
	}
	out := make([]resolvedRenameDeclCandidate, 0, len(locs))
	for _, loc := range locs {
		abs := filepath.Clean(strings.TrimSpace(loc.Path))
		if abs == "" || !strings.HasSuffix(strings.ToLower(abs), ".go") {
			continue
		}
		if eng.CheckWorkspaceFileWrite(abs) != nil {
			continue
		}
		cand := resolvedRenameDeclCandidate{
			absPath: abs,
			line:    loc.Line,
			col:     loc.Col,
		}
		if data, readErr := os.ReadFile(abs); readErr == nil && len(data) > 0 {
			cand.diskSrc = data
			cand.hasBytes = true
		}
		out = append(out, cand)
	}
	return out
}

// --- LSP Symbol Rename (⇧F6 / F2) ---

func (a *App) openRenameSymbol(doc *engine.Document, offset int) {
	if doc == nil {
		return
	}
	if a.warnExternalReadOnly(doc) {
		return
	}
	a.renameSeq++
	seq := a.renameSeq
	a.renameOpen = true
	a.renameDoc = doc
	a.renameOffset = offset
	a.renameLoading = true
	a.renameErr = ""
	a.renameOldName = ""
	a.renameNewName = ""
	a.renameHasStructTag = false
	a.renameSyncTags = false
	a.renameTagTargetAbs = ""
	a.renameTagTargetOffset = 0
	a.renameTagTargetSrc = nil

	if doc.LanguageID == "go" && doc.Buffer != nil {
		src := []byte(doc.Buffer.String())
		if inspectStructFieldHasTag(src, offset) {
			a.renameHasStructTag = true
			a.renameSyncTags = true
			a.renameTagTargetAbs = filepath.Clean(doc.AbsPath)
			a.renameTagTargetOffset = offset
		}
	}

	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		a.renameLoading = false
		return
	}
	needUsageTagLookup := doc.LanguageID == "go" && !a.renameHasStructTag

	if a.isHeadless() {
		if needUsageTagLookup {
			defCtx, defCancel := context.WithTimeout(context.Background(), 2*time.Second)
			cands := resolveRenameDeclCandidates(defCtx, eng, doc, offset)
			defCancel()
			a.applyResolvedRenameTagTarget(doc, seq, cands)
		}
		ctx, cancel := context.WithTimeout(context.Background(), lspPrepareTimeout)
		defer cancel()
		name, err := eng.PrepareRenameAtOffset(ctx, doc, offset)
		a.renameLoading = false
		if err != nil {
			a.renameErr = err.Error()
		} else {
			a.renameOldName = name
			a.renameNewName = name
		}
		return
	}

	if needUsageTagLookup {
		go func() {
			defCtx, defCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer defCancel()
			cands := resolveRenameDeclCandidates(defCtx, eng, doc, offset)
			if len(cands) == 0 {
				return
			}
			a.postUI(func() {
				if a.eng != eng {
					return
				}
				a.applyResolvedRenameTagTarget(doc, seq, cands)
			})
		}()
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspPrepareTimeout)
		defer cancel()
		name, err := eng.PrepareRenameAtOffset(ctx, doc, offset)
		a.postUI(func() {
			if a.eng != eng || seq != a.renameSeq || !a.renameOpen || a.renameDoc != doc {
				return
			}
			a.renameLoading = false
			if err != nil {
				a.renameErr = err.Error()
				return
			}
			a.renameOldName = name
			a.renameNewName = name
		})
	}()
}

func (a *App) commitRenameSymbol() {
	if a.renameDoc == nil {
		a.renameOpen = false
		return
	}
	if a.warnExternalReadOnly(a.renameDoc) {
		a.renameOpen = false
		return
	}
	newName := strings.TrimSpace(a.renameNewName)
	if newName == "" {
		a.renameErr = "请输入新的符号名称"
		return
	}
	if newName == a.renameOldName {
		a.renameOpen = false
		return
	}

	doc := a.renameDoc
	offset := a.renameOffset
	oldName := a.renameOldName
	seq := a.renameSeq
	eng := a.eng
	syncTags := a.renameHasStructTag && a.renameSyncTags

	var tagPlan *gogen.FieldTagRenamePlan
	var fieldLine0 int
	var tagTargetAbs string
	var tagTargetDoc *engine.Document
	var tagTargetWasSaved bool

	if syncTags && doc.LanguageID == "go" {
		if targetSrc, targetOff, abs := a.renameTagSource(); len(targetSrc) > 0 && abs != "" {
			if plan, ok := gogen.InspectStructFieldRename(targetSrc, targetOff, newName); ok && plan != nil {
				tagPlan = plan
				tagTargetAbs = abs
				if tab, ok := a.tabs[abs]; ok && tab != nil && tab.doc != nil && tab.doc.Buffer != nil {
					tagTargetDoc = tab.doc
				} else if doc.Buffer != nil && filepath.Clean(doc.AbsPath) == abs {
					tagTargetDoc = doc
				}
				if tagTargetDoc != nil && tagTargetDoc.Buffer != nil {
					// Capture clean/saved state BEFORE eng.RenameAtOffset mutates the buffer!
					tagTargetWasSaved = !tagTargetDoc.Buffer.Modified()
					clamped := max(0, min(plan.TagStartOffset, tagTargetDoc.Buffer.Len()))
					fieldLine0 = tagTargetDoc.Buffer.Pos(clamped).Line
				} else {
					tagTargetWasSaved = true
					fieldLine0 = byteOffsetLine0(targetSrc, plan.TagStartOffset)
				}
			}
		}
	}

	a.renameLoading = true
	a.renameErr = ""

	finishRename := func(files []string, err error) {
		if seq != a.renameSeq {
			return
		}
		a.renameLoading = false
		if err != nil {
			a.renameErr = err.Error()
			return
		}
		tagSynced := false
		if tagPlan != nil {
			// Re-resolve in case target file is open in tabs.
			targetDoc := tagTargetDoc
			if targetDoc == nil && tagTargetAbs != "" {
				if tab, ok := a.tabs[tagTargetAbs]; ok && tab != nil && tab.doc != nil && tab.doc.Buffer != nil {
					targetDoc = tab.doc
				}
			}
			if targetDoc != nil && !targetDoc.ExternalReadOnly {
				if a.applyStructTagRenameSync(targetDoc, fieldLine0, tagPlan) {
					tagSynced = true
					if tagTargetWasSaved && a.eng != nil {
						_ = a.eng.SaveFile(context.Background(), targetDoc.AbsPath)
					}
				}
			} else if tagTargetAbs != "" {
				if a.applyStructTagRenameSyncToClosedFile(tagTargetAbs, fieldLine0, tagPlan) {
					tagSynced = true
				}
			}
		}
		a.renameOpen = false
		a.refreshFiles()
		a.refreshGit()
		if tagSynced {
			a.statusMsg = fmt.Sprintf("已将 %s 重命名为 %s 并同步更新 struct tag（更新 %d 个文件）", oldName, newName, len(files))
		} else {
			a.statusMsg = fmt.Sprintf("已将 %s 重命名为 %s（更新 %d 个文件）", oldName, newName, len(files))
		}
	}

	if eng == nil || a.winClosed.Load() {
		a.renameLoading = false
		return
	}
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		files, err := eng.RenameAtOffset(ctx, doc, offset, newName)
		finishRename(files, err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		files, err := eng.RenameAtOffset(ctx, doc, offset, newName)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			finishRename(files, err)
		})
	}()
}

// replaceStructTagInBuffer replaces plan.OldTag with plan.NewTag on fieldLine0
// (or within ±5 nearby lines when surrounding rename edits shifted lines),
// using EditRemote to stay undo-coherent with Engine.ApplyWorkspaceEdit.
func replaceStructTagInBuffer(buf *editor.Buffer, fieldLine0 int, plan *gogen.FieldTagRenamePlan) bool {
	if buf == nil || plan == nil || plan.OldTag == "" || plan.NewTag == "" || plan.OldTag == plan.NewTag {
		return false
	}
	text := buf.String()
	lineCount := buf.LineCount()
	if lineCount <= 0 {
		return false
	}

	replaceOnLine := func(line0 int, requireNewField bool) bool {
		if line0 < 0 || line0 >= lineCount {
			return false
		}
		lineStart := buf.Offset(editor.Pos{Line: line0, Col: 0})
		lineEnd := buf.Offset(editor.Pos{Line: line0, Col: 1 << 20})
		if lineStart < 0 || lineEnd < lineStart || lineEnd > len(text) {
			return false
		}
		lineStr := text[lineStart:lineEnd]
		if requireNewField && plan.NewFieldName != "" && !strings.Contains(lineStr, plan.NewFieldName) {
			return false
		}
		idx := strings.Index(lineStr, plan.OldTag)
		if idx < 0 {
			return false
		}
		tagStart := lineStart + idx
		tagEnd := tagStart + len(plan.OldTag)
		buf.EditRemote(editor.Edit{
			Start: tagStart,
			End:   tagEnd,
			Text:  plan.NewTag,
		})
		return true
	}

	if replaceOnLine(fieldLine0, false) {
		return true
	}
	for delta := 1; delta <= 5; delta++ {
		if replaceOnLine(fieldLine0-delta, true) || replaceOnLine(fieldLine0+delta, true) {
			return true
		}
	}
	return false
}

// applyStructTagRenameSync updates the struct field tag on fieldLine0 (or a nearby
// line if surrounding edits shifted line numbers) from plan.OldTag to plan.NewTag.
func (a *App) applyStructTagRenameSync(doc *engine.Document, fieldLine0 int, plan *gogen.FieldTagRenamePlan) bool {
	if doc == nil || doc.Buffer == nil || doc.ExternalReadOnly {
		return false
	}
	if !replaceStructTagInBuffer(doc.Buffer, fieldLine0, plan) {
		return false
	}
	a.syncGeneratedDoc(doc)
	return true
}

func (a *App) applyStructTagRenameSyncToClosedFile(absPath string, fieldLine0 int, plan *gogen.FieldTagRenamePlan) bool {
	absPath = filepath.Clean(strings.TrimSpace(absPath))
	if absPath == "" || plan == nil || plan.OldTag == "" || plan.NewTag == "" || plan.OldTag == plan.NewTag {
		return false
	}
	if a.eng != nil && a.eng.CheckWorkspaceFileWrite(absPath) != nil {
		return false
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return false
	}
	tmpBuf := editor.NewBuffer(string(data))
	if !replaceStructTagInBuffer(tmpBuf, fieldLine0, plan) {
		return false
	}
	if err := os.WriteFile(absPath, []byte(tmpBuf.String()), 0o644); err != nil {
		return false
	}
	return true
}

func (a *App) renameModal(c *ui.Context, p theme.Palette) {
	if !a.renameOpen {
		return
	}
	wincFloatingCard(c, p, &a.renameOpen, 440, func() {
		var submitted bool
		ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				theme.DrawIcon(c, theme.IconCode, 13.5, p.Accent)
				title := "跨文件重命名符号"
				if a.renameOldName != "" {
					title = fmt.Sprintf("重命名 %s", a.renameOldName)
				}
				ui.Text(c, title).FontSize(12.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Text(c, "gopls").FontSize(10.5).TextColor(p.TextDim)
			})

			if a.renameLoading && a.renameNewName == "" {
				ui.Text(c, "正在向 gopls 查询符号信息...").FontSize(11.5).TextColor(p.TextMuted)
			} else {
				inp := ui.TextInput(c, &a.renameNewName).FillWidth().AutoFocus().Placeholder("输入新符号名...")
				if inp.Submitted() {
					submitted = true
				}
			}

			if a.renameHasStructTag && a.renameDoc != nil {
				targetSrc, targetOff, targetAbs := a.renameTagSource()
				if len(targetSrc) > 0 {
					chkLabel := "同步更新 json/yaml/db struct tag"
					if targetAbs != "" && filepath.Clean(a.renameDoc.AbsPath) != targetAbs {
						chkLabel = fmt.Sprintf("同步更新 json/yaml/db struct tag (%s)", filepath.Base(targetAbs))
					}
					ui.Column(c.Key("ren-tag-sync-box")).FillWidth().Gap(6).Children(func() {
						chkRow := ui.Row(c.Key("ren-sync-tags-row")).FillWidth().Gap(7).AlignItems(ui.Center).
							Padding(2, 0).Cursor(ui.CursorPointer)
						var chkClicked bool
						chkRow.Children(func() {
							if wincMicroCheckbox(c, p, "ren-sync-tags-chk", a.renameSyncTags, "同步更新 struct tag") {
								chkClicked = true
								a.renameSyncTags = !a.renameSyncTags
							}
							ui.Text(c, chkLabel).FontSize(11.5).TextColor(p.Text).SingleLine().Ellipsis("…")
						})
						if chkRow.Clicked() && !chkClicked {
							a.renameSyncTags = !a.renameSyncTags
						}

						candidate := strings.TrimSpace(a.renameNewName)
						if a.renameSyncTags && candidate != "" && candidate != a.renameOldName {
							if plan, ok := gogen.InspectStructFieldRename(targetSrc, targetOff, candidate); ok && plan != nil {
								preview := fmt.Sprintf("%s → %s", plan.OldTag, plan.NewTag)
								ui.Row(c.Key("ren-tag-preview")).FillWidth().Padding(5, 8).Radius(5).
									Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
									txt := ui.Text(c, preview).FontSize(11).TextColor(p.Accent).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
									if a.cfg.FontFamily != "" {
										txt.Font(a.cfg.FontFamily)
									}
								})
							}
						}
					})
				}
			}

			if a.renameErr != "" {
				ui.Text(c, "⚠ "+a.renameErr).FontSize(11).TextColor(p.Error)
			}

			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "Enter 应用 · Esc 取消").FontSize(10.5).TextColor(p.TextDim).Grow(1)
				if wincPillBtn(c, p, "ren-cancel", "取消", false) {
					a.renameOpen = false
				}
				if wincPillBtn(c, p, "ren-ok", "重命名", true) && !a.renameLoading {
					submitted = true
				}
			})
		})
		if submitted && !a.renameLoading {
			a.commitRenameSymbol()
		}
	})
}

// --- LSP Quick Fix & Auto-Import (⌥Enter / ⌘.) ---

func (a *App) openQuickFix(doc *engine.Document, offset int) {
	a.openQuickFixRange(doc, offset, offset)
}

func (a *App) openQuickFixRange(doc *engine.Document, startOffset, endOffset int) {
	if doc == nil {
		return
	}
	a.quickFixOpen = true
	a.quickFixLoading = true
	a.quickFixErr = ""
	a.quickFixItems = nil
	a.quickFixSelIdx = 0

	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		a.quickFixLoading = false
		return
	}
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), lspPrepareTimeout)
		defer cancel()
		items, err := eng.CodeActionsForRange(ctx, doc, startOffset, endOffset)
		a.quickFixLoading = false
		if err != nil {
			a.quickFixErr = err.Error()
		} else {
			a.quickFixItems = items
		}
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspPrepareTimeout)
		defer cancel()
		items, err := eng.CodeActionsForRange(ctx, doc, startOffset, endOffset)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			a.quickFixLoading = false
			if err != nil {
				a.quickFixErr = err.Error()
				return
			}
			a.quickFixItems = items
			a.quickFixSelIdx = 0
		})
	}()
}

func (a *App) applyQuickFixItem(act engine.CodeActionInfo) {
	a.quickFixOpen = false
	eng := a.eng
	if eng == nil || a.winClosed.Load() {
		return
	}
	a.statusMsg = "正在应用: " + act.Title
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		if _, err := eng.ApplyCodeAction(ctx, act); err != nil {
			a.statusMsg = "修复失败: " + err.Error()
		} else {
			a.statusMsg = "已应用: " + act.Title
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		_, err := eng.ApplyCodeAction(ctx, act)
		a.postUI(func() {
			if a.eng != eng {
				return
			}
			if err != nil {
				a.statusMsg = "修复失败: " + err.Error()
			} else {
				a.refreshFiles()
				a.refreshGit()
				a.statusMsg = "已应用: " + act.Title
			}
		})
	}()
}

func (a *App) quickFixModal(c *ui.Context, p theme.Palette) {
	if !a.quickFixOpen {
		return
	}
	if len(a.quickFixItems) > 0 {
		if a.quickFixSelIdx >= len(a.quickFixItems) {
			a.quickFixSelIdx = 0
		} else if a.quickFixSelIdx < 0 {
			a.quickFixSelIdx = len(a.quickFixItems) - 1
		}
	}

	wincFloatingCard(c, p, &a.quickFixOpen, 480, func() {
		ui.Column(c).FillWidth().MaxHeight(340).Children(func() {
			ui.Row(c).Height(34).Padding(0, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconAI, 13, p.Warning)
				ui.Text(c, "快速修复与自动导包 (Quick Fix)").FontSize(12).Bold().TextColor(p.Text).Grow(1)
				ui.Text(c, "Enter 应用 · Esc").FontSize(10).TextColor(p.TextDim)
			})

			if len(a.quickFixItems) > 0 {
				if c.Shortcut(0, ui.KeyDown) {
					a.quickFixSelIdx = (a.quickFixSelIdx + 1) % len(a.quickFixItems)
				}
				if c.Shortcut(0, ui.KeyUp) {
					a.quickFixSelIdx = (a.quickFixSelIdx - 1 + len(a.quickFixItems)) % len(a.quickFixItems)
				}
				if c.Shortcut(0, ui.KeyEnter) {
					a.applyQuickFixItem(a.quickFixItems[a.quickFixSelIdx])
					return
				}
			}

			ui.Scroll(c).Grow(1).FillWidth().MaxHeight(300).Children(func() {
				ui.Column(c).Padding(6).Gap(2).Children(func() {
					if a.quickFixLoading {
						ui.Text(c, "正在向 gopls 查询可用修复...").FontSize(12).TextColor(p.TextMuted).Padding(10)
						return
					}
					if a.quickFixErr != "" {
						ui.Text(c, "⚠ "+a.quickFixErr).FontSize(11.5).TextColor(p.Error).Padding(10)
						return
					}
					if len(a.quickFixItems) == 0 {
						ui.Text(c, "当前位置暂无 gopls 内置修复建议").FontSize(11.5).TextColor(p.TextMuted).Padding(8, 10, 4, 10)
					}
					for i, act := range a.quickFixItems {
						idx := i
						item := act
						sel := idx == a.quickFixSelIdx
						row := ui.Row(c.Key(fmt.Sprintf("qf-%d-%s", idx, item.Title))).
							Height(30).Padding(0, 10).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
						if sel {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							tag := "修复"
							tagCol := p.Warning
							if strings.Contains(item.Kind, "organizeImports") {
								tag = "导包"
								tagCol = p.Success
							} else if strings.HasPrefix(item.Kind, "refactor") {
								tag = "重构"
								tagCol = p.Accent
							}
							ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).
								Background(tagCol.Alpha(0.16)).Children(func() {
								ui.Text(c, tag).FontSize(9.5).Bold().TextColor(tagCol)
							})
							lbl := ui.Text(c, item.Title).FontSize(12).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if sel {
								lbl.Bold().TextColor(p.Text)
							} else {
								lbl.TextColor(p.TextMuted)
							}
						})
						if row.Clicked() {
							a.applyQuickFixItem(item)
						}
					}
					// Gode-native AI Quick Fix entry (Reviewer: ⌥↵ / ⌘. on gopls diagnostics -> AI Fix!)
					if tab := a.currentTab(); tab != nil && tab.doc != nil {
						curLine1 := tab.editor.CursorPos().Line + 1
						var lineDiags []engine.DiagnosticInfo
						if allDiags, err := a.eng.Diagnostics(context.Background(), tab.doc.AbsPath); err == nil {
							for _, d := range allDiags {
								if d.Line == curLine1 {
									lineDiags = append(lineDiags, d)
								}
							}
						}
						aiTitle := a.tr("使用 AI 修复当前位置代码", "Fix at Cursor with AI")
						if len(lineDiags) > 0 {
							aiTitle = fmt.Sprintf(a.tr("使用 AI 修复诊断：%s", "Fix Diagnostic with AI: %s"), lineDiags[0].Message)
						}
						aiRow := ui.Row(c.Key("qf-ai-fix")).Height(30).Padding(0, 10).Gap(8).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.AIViolet.Alpha(0.10)).Cursor(ui.CursorPointer)
						if aiRow.Hovered() {
							aiRow.Background(p.AIViolet.Alpha(0.20))
						}
						aiRow.Children(func() {
							ui.Row(c).Height(18).Padding(0, 6).Center().Radius(4).Background(p.AIViolet.Alpha(0.20)).Children(func() {
								theme.DrawIcon(c, theme.IconAI, 10, p.AIViolet)
							})
							ui.Text(c, aiTitle).FontSize(12).Bold().TextColor(p.AIViolet).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						})
						if aiRow.Clicked() {
							a.quickFixOpen = false
							var snippet strings.Builder
							fmt.Fprintf(&snippet, "%s:%d\n%s\n", tab.doc.RelPath, curLine1, tab.doc.Buffer.Line(curLine1-1))
							for _, d := range lineDiags {
								fmt.Fprintf(&snippet, "Diagnostic [%s]: %s\n", d.Severity, d.Message)
							}
							prompt := fmt.Sprintf(a.tr("请修复 %s 第 %d 行的编译诊断/问题，并确保通过类型检查。", "Fix the diagnostic at %s:%d and verify compilation."), tab.doc.RelPath, curLine1)
							a.openAIWithPrompt(prompt, []ai.ContextAttachment{{
								Kind:      "diagnostics",
								Label:     fmt.Sprintf("%s:L%d", tab.doc.RelPath, curLine1),
								Path:      tab.doc.RelPath,
								StartLine: curLine1,
								EndLine:   curLine1,
								Content:   snippet.String(),
							}}, false)
						}
					}
				})
			})
		})
	})
}

// --- Winc Project Switcher & Native Folder Picker ---

func (a *App) openProjectPicker() {
	a.projectPickerOpen = true
}

func (a *App) pickFolderAndSwitch() {
	a.projectPickerOpen = false
	win := a.windowSnapshot()
	if win == nil {
		return
	}
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:      win,
			Title:       "打开项目文件夹",
			ButtonLabel: "打开",
			Directory:   true,
		})
		if err != nil || len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			return
		}
		target := filepath.Clean(paths[0])
		a.postUI(func() {
			a.switchWorkspace(target)
		})
	}()
}

func (a *App) pickFolderAndAddToWorkspace() {
	a.projectPickerOpen = false
	win := a.windowSnapshot()
	if win == nil {
		return
	}
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:      win,
			Title:       a.tr("添加文件夹到当前工作区", "Add Folder to Workspace"),
			ButtonLabel: a.tr("添加", "Add"),
			Directory:   true,
		})
		if err != nil || len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			return
		}
		target := filepath.Clean(paths[0])
		a.postUI(func() {
			a.addFolderToWorkspace(target)
		})
	}()
}

func (a *App) updateWindowWorkspaceTitle() {
	win := a.windowSnapshot()
	if win == nil || a.eng == nil {
		return
	}
	roots := a.eng.WorkspaceRoots()
	base := filepath.Base(a.eng.RootDir())
	if len(roots) > 1 {
		win.SetTitle(fmt.Sprintf(a.tr("Gode — %s · 工作区含 %d 个项目", "Gode — %s · Workspace with %d projects"), base, len(roots)))
	} else {
		win.SetTitle(fmt.Sprintf("Gode — %s", base))
	}
}

// addFolderToWorkspace attaches an additional project folder to the current
// multi-root workspace without opening a separate window.
func (a *App) addFolderToWorkspace(dir string) {
	if a.eng == nil {
		return
	}
	wasMulti := a.eng.IsMultiRoot()
	primaryAlias := ""
	if roots := a.eng.WorkspaceRoots(); len(roots) > 0 {
		primaryAlias = roots[0].Name
	}

	root, added, err := a.eng.AddWorkspaceRoot(dir)
	if err != nil {
		a.statusMsg = a.tr("添加文件夹失败: ", "Add folder failed: ") + err.Error()
		a.notifyToast(a.tr("添加文件夹失败", "Add Folder Failed"), err.Error(), "error")
		return
	}
	a.projectPickerOpen = false
	if !added {
		a.expandedDirs[root.Name] = true
		a.statusMsg = fmt.Sprintf(a.tr("目录已在工作区中: %s", "Folder already in workspace: %s"), root.Name)
		a.notifyToast(a.tr("目录已在工作区中", "Already in Workspace"), root.Name, "info")
		return
	}

	// Preserve currently expanded folders inside the primary root when transitioning 1 -> 2 roots.
	if !wasMulti && primaryAlias != "" {
		remapped := make(map[string]bool, len(a.expandedDirs)+2)
		for k, v := range a.expandedDirs {
			if !v || k == "" {
				continue
			}
			remapped[primaryAlias+"/"+k] = true
		}
		remapped[primaryAlias] = true
		a.expandedDirs = remapped
	}
	a.expandedDirs[root.Name] = true
	a.clearTreeSelection()
	a.focusSidebar(sidebarFiles)

	config.RecordRecentWorkspace(&a.cfg, root.Dir)
	a.persistSettings()
	a.saveSession()
	a.updateWindowWorkspaceTitle()
	syncWindowHubRoot(a)

	invalidateTreeModTimeCache()
	a.refreshFiles()
	a.refreshGit()
	a.invalidateExternalLibraries(true)
	a.refreshDepsModules(false)
	a.statusMsg = fmt.Sprintf(a.tr("已添加目录到工作区: %s", "Added folder to workspace: %s"), root.Name)
	a.notifyToast(a.tr("已添加到工作区", "Folder Added to Workspace"), root.Name, "success")
}

// removeFolderFromWorkspace detaches a secondary folder from the current workspace,
// closing any tabs belonging to it and keeping disk files untouched.
func (a *App) removeFolderFromWorkspace(dir string) {
	if a.eng == nil {
		return
	}
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" {
		return
	}
	removedName := filepath.Base(cleanDir)
	for _, r := range a.eng.WorkspaceRoots() {
		if filepath.Clean(r.Dir) == cleanDir {
			removedName = r.Name
			break
		}
	}
	primaryAlias := ""
	if roots := a.eng.WorkspaceRoots(); len(roots) > 0 {
		primaryAlias = roots[0].Name
	}

	// Compute the full set before detaching. The engine closes leases by
	// their physical mount, which may differ from the visible tab path.
	prefix := cleanDir + string(filepath.Separator)
	var toClose []string
	for path, t := range a.tabs {
		affected := path == cleanDir || strings.HasPrefix(path, prefix)
		if e := t.surface; e != nil {
			if e.busy && e.file == nil {
				a.statusMsg = a.tr("请等待文件编辑器完成打开。", "Wait for the file editor to open.")
				return
			}
			affected = affected || e.file.UsesMount(cleanDir)
			if affected && (t.modified() || e.busy) {
				a.projectPickerOpen = false
				a.requestCloseTab(path)
				return
			}
		}
		if affected {
			toClose = append(toClose, path)
		}
	}
	if file := a.eng.UnsavedFileInDirectory(cleanDir); file != "" {
		a.projectPickerOpen = false
		a.openFileTab(file)
		a.statusMsg = a.tr("请先保存或放弃未保存的修改，再移除项目。", "Save or discard unsaved changes before removing this project.")
		a.notifyToast(a.tr("项目有未保存的修改", "Project has unsaved changes"), a.statusMsg, "warning")
		return
	}
	if err := a.eng.RemoveWorkspaceRoot(cleanDir); err != nil {
		a.statusMsg = a.tr("移除目录失败: ", "Remove folder failed: ") + err.Error()
		a.notifyToast(a.tr("移除目录失败", "Remove Folder Failed"), err.Error(), "warning")
		return
	}

	// Close any open primary/split tabs rooted under the removed directory.
	for _, abs := range toClose {
		a.closeTab(abs)
		// A split-only document has no entry in openOrder. closeTab
		// removes its split but leaves the cached tab in that case.
		if tab := a.tabs[abs]; tab != nil && tab.surface == nil {
			delete(a.tabs, abs)
		}
	}
	if len(a.splitOpenOrder) > 0 {
		kept := a.splitOpenOrder[:0]
		for _, abs := range a.splitOpenOrder {
			if abs == cleanDir || strings.HasPrefix(abs, prefix) {
				continue
			}
			kept = append(kept, abs)
		}
		a.splitOpenOrder = kept
	}
	if a.splitAbs == cleanDir || strings.HasPrefix(a.splitAbs, prefix) {
		if len(a.splitOpenOrder) > 0 {
			a.splitAbs = a.splitOpenOrder[len(a.splitOpenOrder)-1]
		} else {
			a.splitAbs = ""
			a.splitEditor = nil
			a.splitOpen = false
		}
	}

	// Clean expandedDirs (and unwrap primary prefix when returning 2 -> 1 root).
	delete(a.expandedDirs, removedName)
	remPrefix := removedName + "/"
	for k := range a.expandedDirs {
		if strings.HasPrefix(k, remPrefix) {
			delete(a.expandedDirs, k)
		}
	}
	if !a.eng.IsMultiRoot() && primaryAlias != "" {
		unwrapped := make(map[string]bool, len(a.expandedDirs))
		pPrefix := primaryAlias + "/"
		for k, v := range a.expandedDirs {
			if !v {
				continue
			}
			if strings.HasPrefix(k, pPrefix) {
				unwrapped[strings.TrimPrefix(k, pPrefix)] = true
			}
		}
		a.expandedDirs = unwrapped
	}
	a.clearTreeSelection()
	delete(a.gitStatusByRoot, cleanDir)
	a.syncPluginConfigSnapshot()
	if a.emptyProjectRoot == cleanDir {
		a.emptyProjectRoot = ""
	}
	if a.pinnedGitRoot == cleanDir || !a.eng.IsMultiRoot() {
		a.pinnedGitRoot = ""
	}
	if filepath.Clean(a.activeGitRoot) == cleanDir || a.pinnedGitRoot == "" {
		a.setActiveGitRoot(a.activeProjectRoot())
	}
	delete(a.gitStatesByRoot, cleanDir)

	a.saveSession()
	a.updateWindowWorkspaceTitle()
	syncWindowHubRoot(a)
	invalidateTreeModTimeCache()
	a.refreshFiles()
	a.refreshGit()
	for k := range a.depsGraphs {
		if k == cleanDir || strings.HasPrefix(k, prefix) {
			delete(a.depsGraphs, k)
		}
	}
	for k := range a.depsLoading {
		if k == cleanDir || strings.HasPrefix(k, prefix) {
			delete(a.depsLoading, k)
		}
	}
	for k := range a.depsErrors {
		if k == cleanDir || strings.HasPrefix(k, prefix) {
			delete(a.depsErrors, k)
		}
	}
	for k := range a.depsActiveProfiles {
		if k == cleanDir || strings.HasPrefix(k, prefix) {
			delete(a.depsActiveProfiles, k)
		}
	}
	for k := range a.manifestDirtyPaths {
		if k == cleanDir || strings.HasPrefix(k, prefix) {
			delete(a.manifestDirtyPaths, k)
		}
	}
	a.invalidateExternalLibraries(true)
	a.refreshDepsModules(false)
	a.statusMsg = fmt.Sprintf(a.tr("已从工作区移除: %s", "Removed from workspace: %s"), removedName)
	a.notifyToast(a.tr("已从工作区移除", "Folder Removed"), removedName, "info")
}

func (a *App) pickFolderAndOpenNewWindow() {
	a.projectPickerOpen = false
	win := a.windowSnapshot()
	if win == nil {
		return
	}
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:      win,
			Title:       "在新窗口中打开项目文件夹",
			ButtonLabel: "新窗口打开",
			Directory:   true,
		})
		if err != nil || len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			return
		}
		target := filepath.Clean(paths[0])
		a.postUI(func() {
			a.openWorkspaceInNewWindow(target)
		})
	}()
}

func (a *App) openWorkspaceInNewWindow(dir string) {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" {
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		a.statusMsg = "无法打开目录: " + dir
		return
	}
	a.projectPickerOpen = false
	config.RecordRecentWorkspace(&a.cfg, dir)
	a.persistSettings()
	if FocusExistingWindow(dir) {
		a.statusMsg = a.tr("已切换到已打开的窗口: ", "Focused existing window: ") + filepath.Base(dir)
		return
	}
	if a.onOpenNewWindow != nil {
		a.onOpenNewWindow(dir)
		a.statusMsg = "已在新窗口打开项目: " + filepath.Base(dir)
		return
	}
	// Fallback when running standalone/headless without multi-window launcher
	a.switchWorkspace(dir)
}

// switchWorkspace hot-switches the live window to a new project directory:
// stops old gopls/watcher/terminals, creates a new Engine, rebinds IPC socket,
// refreshes file tree & Git, and persists the project into RecentWorkspaces.
func (a *App) switchWorkspace(dir string) {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" {
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		a.statusMsg = "无法打开目录: " + dir
		return
	}
	if a.eng != nil && git.SamePath(dir, a.eng.RootDir()) {
		a.projectPickerOpen = false
		return
	}

	if a.preventFileEditorExit() {
		return
	}
	newEng, err := engine.New(dir, "gui")
	if err != nil {
		a.statusMsg = "切换项目失败: " + err.Error()
		return
	}

	a.stopAllTimers()
	a.plugins.wfRun.seq++
	if a.plugins.wfRun.cancel != nil {
		a.plugins.wfRun.cancel()
		a.plugins.wfRun.cancel = nil
		a.plugins.wfRun.Active = false
	}
	a.saveSession()
	a.releaseFileEditors("")
	a.cancelDevelopment()
	oldEng := a.eng
	oldMgr := a.ai.mgr
	oldSchedules := a.detachWorkspaceSchedules()
	a.closeAllTerminals()

	a.setEngine(newEng)
	a.plugins.activeSidebarKey = ""
	a.plugins.sidebars = nil
	if a.sidebarTab == sidebarPlugins {
		a.sidebarTab = sidebarFiles
	}
	var navigationSession *config.WorkspaceSession
	if a.cfgPath == config.DefaultPath() {
		navigationSession = config.LoadSession(newEng.RootDir())
	}
	restoreWorkspace := navigationSession != nil && len(navigationSession.ExtraRoots) > 0
	if !restoreWorkspace {
		a.restorePluginNavigation(navigationSession)
		a.restoreEditorDefaults(navigationSession)
	}
	a.syncPluginConfigSnapshot()
	newEng.SetGUIAttached(true)
	newEng.SetMCPPolicy(a.cfg.MCPMode, false)
	a.bindEngineHooks(newEng)
	if a.cfgPath == config.DefaultPath() {
		cpPath := config.AICheckpointPath(newEng.RootDir())
		newEng.SetCheckpointStorePath(cpPath)
		_ = newEng.LoadCheckpointState()
	}

	// Reset workspace UI state cleanly (including diff tabs, split pane, and Git Log state)
	a.tabs = make(map[string]*editorTab)
	a.openOrder = nil
	a.tabMRU = nil
	a.activeAbs = ""
	a.editingSplit, a.gitRepoPickerOpen, a.gitOverviewCollapsed = false, false, false
	a.emptyProjectRoot, a.pinnedGitRoot = "", ""
	a.gitStatesByRoot = nil
	a.diffUndoStack, a.diffRedoStack = nil, nil
	a.provisionalAbs = ""
	a.diffTabs = nil
	a.activeDiffKey = ""
	a.splitOpen = false
	a.splitAbs = ""
	a.splitOpenOrder = nil
	a.splitEditor = nil
	a.expandedDirs = make(map[string]bool)
	a.treeSelectedDir = ""
	a.treeSelected = make(map[string]bool)
	a.treeAnchorRel = ""
	a.treeFocusedRel = ""
	a.pendingTreeReveal = ""
	a.pendingTreeFocusScroll = ""
	a.treeDeleteConfirm = false
	a.treeDeleteTargets = nil
	a.treeFilter = ""
	a.treeEditMode = ""
	a.navBack = nil
	a.navForward = nil
	a.closeNavChoices()
	a.searchResults = nil
	a.usagesItems = nil
	a.usagesCollapsed = nil
	a.findBarOpen = false
	a.renameOpen = false
	a.renameDoc = nil
	a.renameTagTargetAbs = ""
	a.renameTagTargetOffset = 0
	a.renameTagTargetSrc = nil
	a.renameHasStructTag = false
	a.renameSyncTags = false
	a.genModalOpen = false
	a.genDoc = nil
	a.genStruct = nil
	a.genFunc = nil
	a.genStructFallback = false
	a.genFuncFallback = false
	a.quickFixOpen = false
	a.projectPickerOpen = false
	a.lspScopeOpen = false
	a.goplsRSSBytes = 0
	a.goplsProcCount = 0
	a.goplsRSSCheckedAt = time.Time{}
	a.fsUndoStack = nil
	a.fsRedoStack = nil
	a.lastFSActionAt = time.Time{}
	a.lastTextUndoAt = time.Time{}
	a.treeClipPaths = nil
	a.treeClipCut = false
	a.closedTabs = nil
	clear(a.mediaCache)
	clear(a.debugPathCache)
	a.gitCommitMsg = ""
	a.gitAmend = false
	a.page = 0

	// Reset Dependencies, External Libraries, Hierarchy, Profiler/Diff, Benchstat, and Selection state.
	a.cancelDepsAction()
	a.depsSeq++
	a.depsActionSeq++
	a.depsModules = nil
	a.depsGraphs = make(map[string]*deps.DependencyGraph)
	a.depsLoading = make(map[string]bool)
	a.depsErrors = make(map[string]string)
	a.depsExpandedNodes = make(map[string]bool)
	a.depsActiveProfiles = make(map[string]map[string]bool)
	a.depsFilterQuery = ""
	a.depsActionRunning = false
	a.depsActionTitle = ""
	a.depsActionOutput = ""
	a.depsUpdatingUpdates = false
	a.depsCheckingVulns = false
	a.manifestDirtyPaths = nil

	a.extLibsSeq++
	a.extLibsRoots = nil
	a.extLibsLoaded = false
	a.extLibsLoading = false
	a.extLibsNodeOpen = make(map[string]bool)
	a.extLibsDirCache = make(map[string][]engine.ExternalDirEntry)

	a.hierSeq++
	a.hierMode = ""
	a.hierDirection = ""
	a.hierSymbol = ""
	a.hierRoots = nil
	a.hierExpanded = nil
	a.hierChildren = nil
	a.hierLoadingKeys = nil
	a.hierSelectedKey = ""
	a.hierSelectedNode = nil
	a.hierLoading = false
	a.hierErr = ""

	a.profFlameSearch = ""
	a.profFlameZoomPath = nil
	a.profFlameHovered = nil
	a.profDiffBasePath = ""
	a.profDiffGraph = nil
	a.profDiffLoading = false
	a.profDiffErr = ""
	a.profFlameHits = nil
	a.selectedProfIdx = 0

	a.benchPkgInput = ""
	a.benchRegexInput = ""
	a.benchCountInput = ""
	a.benchLabelInput = ""
	a.benchRunning = false
	a.benchErr = ""
	a.benchBaseID = ""
	a.benchCurrID = ""

	a.selRangeStack = nil
	a.selRangeDocAbs = ""
	a.selRangeIdx = 0
	a.discoveredMains = nil
	a.discoveredMainsRoot = ""

	a.gitRepo = git.NewRepo(dir)
	a.activeGitRoot = newEng.RootDir()
	a.resetGitStateForRepoSwitch(a.activeGitRoot, false)
	winID := a.windowID()
	releaseWindowLiveSchedulerWithMgr(a.appHub(), winID, oldMgr)
	unregisterWindowHubMgr(winID, oldMgr)
	if hub := a.appHub(); hub != nil {
		hub.RotateWindowEpoch(winID)
		if hub != ai.GlobalHub() {
			ai.GlobalHub().RotateWindowEpoch(winID)
		}
	} else {
		ai.GlobalHub().RotateWindowEpoch(winID)
	}
	a.agents.reviewTabs = nil
	a.agents.activeReviewKey = ""
	a.agents.newTaskModalOpen = false
	a.agents.deleteModalOpen = false
	a.agents.deleteBusy = false
	a.agents.sessionsCache = nil
	a.agents.sessionsLoadedAt = time.Time{}
	a.agents.sessionsLoading = false
	a.resetAIForWorkspaceSwitch()
	a.ai.onInspectDelegation = a.openDelegationChildCenterTab
	if a.windowSnapshot() != nil {
		a.startWorkspaceSchedules()
	}

	config.RecordRecentWorkspace(&a.cfg, dir)
	a.persistSettings()
	persistOpenWindowsSnapshot()
	syncWindowHubRoot(a)

	if win := a.windowSnapshot(); win != nil {
		win.SetTitle(fmt.Sprintf("Gode — %s", filepath.Base(dir)))
	}
	if a.onWorkspaceSwitch != nil {
		a.onWorkspaceSwitch(newEng)
	}

	// Configure multi-language LSPs (lazy on-demand start!) before opening the initial file.
	lspConfigs := a.cfg.BuildLSPConfigsForWorkspace(dir)
	newEng.ConfigureLSPs(lspConfigs)
	a.applyFormatterConfig(newEng)
	newEng.SetAutoStartLSP(true)

	// Reopening a multi-project workspace in the current window must use
	// the same aliases, tabs and repository pin as a cold start. Refresh
	// once below after all the roots have been mounted.
	if restoreWorkspace {
		deferred := a.deferWorkspaceInit
		a.deferWorkspaceInit = true
		a.restoreSession(navigationSession)
		a.deferWorkspaceInit = deferred
		a.updateWindowWorkspaceTitle()
		syncWindowHubRoot(a)
	}

	// Re-detect dependency modules (and refresh External Libraries if expanded) for the new workspace.
	a.refreshDepsModules(false)
	if a.extLibsExpanded {
		a.refreshExternalLibrariesAsync()
	}

	// Start progressive Git refresh immediately (Stage 1 status returns in ~30-60ms).
	a.refreshGit()
	a.scheduleGitAutoFetch()

	// Walk workspace files off the UI thread when running with a window so large
	// projects switch instantaneously without blocking rendering or Git updates.
	if a.isHeadless() {
		a.refreshFiles()
		if initial := pickInitialFile(a.files); len(a.openOrder) == 0 && initial != "" {
			a.openFileTab(initial)
		}
		if activeTab := a.currentTab(); activeTab != nil && activeTab.doc != nil && !activeTab.doc.Meta().LargeFile && !activeTab.doc.Meta().BinaryFile {
			newEng.EnsureLSPForDoc(activeTab.doc)
		}
	} else if !a.winClosed.Load() {
		a.setWorkspaceFiles(nil)
		a.workspaceDirs = nil
		invalidateTreeModTimeCache()
		go func() {
			files, listErr := newEng.ListFiles(context.Background(), "")
			dirs := newEng.ListWorkspaceDirs()
			a.postUI(func() {
				if a.eng != newEng {
					return
				}
				if listErr == nil {
					a.setWorkspaceFiles(files)
				}
				a.workspaceDirs = dirs
				invalidateTreeModTimeCache()
				if len(a.openOrder) == 0 {
					if initial := pickInitialFile(a.files); initial != "" {
						a.openFileTab(initial)
						if activeTab := a.currentTab(); activeTab != nil && activeTab.doc != nil && !activeTab.doc.Meta().LargeFile && !activeTab.doc.Meta().BinaryFile {
							newEng.EnsureLSPForDoc(activeTab.doc)
						}
					}
				}
			})
		}()
	}
	go func() {
		oldSchedules.close()
		if oldMgr != nil {
			oldMgr.Close()
		}
		if oldEng != nil {
			_ = oldEng.Close()
			debug.FreeOSMemory()
		}
		newEng.StartWatcher(1200 * time.Millisecond)
	}()

	a.statusMsg = "已切换项目: " + filepath.Base(dir)
}

func (a *App) projectPickerModal(c *ui.Context, p theme.Palette) {
	if !a.projectPickerOpen {
		return
	}
	curRoot := filepath.Clean(a.eng.RootDir())
	roots := a.eng.WorkspaceRoots()
	attachedSet := make(map[string]bool, len(roots))
	for _, r := range roots {
		attachedSet[filepath.Clean(r.Dir)] = true
	}
	recents := a.cfg.RecentWorkspaces
	if len(roots) > 1 {
		// Attached projects are switched in-place. Only other entries below
		// replace the current window, so never offer both actions for a root.
		recents = slices.DeleteFunc(slices.Clone(recents), func(dir string) bool { return attachedSet[filepath.Clean(dir)] })
	} else if len(recents) == 0 {
		recents = []string{curRoot}
	}
	_, vh := a.viewportSize(c)
	maxHeight := min(float32(560), vh-44)

	wincFloatingCard(c, p, &a.projectPickerOpen, 500, func() {
		ui.Column(c).FillWidth().MaxHeight(maxHeight).Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 12).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				title := a.tr("项目与多根目录工作区", "Projects & Multi-Root Workspace")
				if len(roots) > 1 {
					title = a.tr("工作区项目", "Workspace projects")
				}
				ui.Text(c, title).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if wincPillBtn(c, p, "proj-add-folder", a.tr("+ 添加目录", "+ Add Folder"), true) {
					a.pickFolderAndAddToWorkspace()
				}
				if wincPillBtn(c, p, "proj-new-win", a.tr("新窗口", "New Window"), false) {
					a.pickFolderAndOpenNewWindow()
				}
				if wincPillBtn(c, p, "proj-open-dir", a.tr("切换目录", "Open..."), false) {
					a.pickFolderAndSwitch()
				}
			})

			// Current Workspace Roots section (shown when 2+ folders attached, or as compact overview)
			if len(roots) > 1 {
				ui.Column(c).FillWidth().Padding(8, 10, 6, 10).Gap(3).Background(p.GroupBg.Alpha(0.45)).
					BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					ui.Textf(c, a.tr("切换项目 · 当前窗口有 %d 个项目", "Switch project · %d in this window"), len(roots)).
						FontSize(10.5).Bold().TextColor(p.TextMuted).Padding(0, 4, 2, 4)
					ui.Scroll(c.Key("attached-projects")).FillWidth().MaxHeight(max(90, maxHeight*.37)).Children(func() {
						ui.Column(c).FillWidth().Gap(3).Children(func() {
							for ri, r := range roots {
								rc := r
								isPrimary := ri == 0
								remove := false
								rRow := ui.Row(c.Key("wsroot-row:"+rc.Dir)).Height(46).FillWidth().Padding(0, 8).Gap(8).
									AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
									Label(a.tr("切换到项目 ", "Switch to project ") + rc.Name).Tooltip(rc.Dir)
								if rRow.Hovered() {
									rRow.Background(p.Hover)
								}
								rRow.Children(func() {
									ui.Row(c).Width(20).Height(20).Center().Radius(5).Background(p.Accent.Alpha(0.16)).Children(func() {
										ui.Text(c, projectMonogram(rc.Name)).FontSize(8.5).Bold().TextColor(p.Accent)
									})
									ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
										ui.Text(c, rc.Name).FontSize(12).Bold().TextColor(p.Text).FillWidth().SingleLine().Ellipsis("…")
										sub := rc.Dir
										if a.cfg.ModuleEnabled("git") {
											sub = a.gitRootBranch(rc)
										}
										ui.Text(c, sub).FontSize(10.5).TextColor(p.TextMuted).FillWidth().SingleLine().Ellipsis("…").Tooltip(sub)
									})
									if a.activeProjectRoot() == rc.Dir {
										ui.Text(c, a.tr("当前编辑", "Editing")).FontSize(10.5).TextColor(p.Success)
									}
									if a.pinnedGitRoot == rc.Dir {
										theme.DrawIcon(c, theme.IconPin, 12, p.Warning)
										ui.Text(c, a.tr("Git 已固定", "Git pinned")).FontSize(10.5).TextColor(p.Warning).SingleLine()
									}
									if isPrimary {
										ui.Text(c, a.tr("主目录", "Primary")).FontSize(10).TextColor(p.Accent)
									} else {
										if wincIconBtn(c, p, "wsroot-rm:"+rc.Dir, theme.IconClose, 20, false, false, a.tr("从工作区移除", "Remove from Workspace")) {
											remove = true
										}
									}
								})
								if remove {
									a.removeFolderFromWorkspace(rc.Dir)
								} else if rRow.Clicked() {
									a.selectWorkspaceProject(rc)
								}
							}
						})
					})
				})
				if len(recents) > 0 {
					ui.Text(c, a.tr("最近的其他工作区", "Other recent workspaces")).FontSize(10.5).Bold().TextColor(p.TextMuted).Padding(8, 14, 2, 14)
				}
			}

			// Recent Workspaces List
			ui.Scroll(c).Grow(1).FillWidth().MaxHeight(260).Children(func() {
				ui.Column(c).Padding(6).Gap(2).Children(func() {
					badgeBg := ui.Hex("#B8C1D1")
					badgeFg := ui.Hex("#181A1E")
					if !p.Dark {
						badgeBg = ui.Hex("#D5DBE7")
						badgeFg = ui.Hex("#1F2329")
					}
					for _, dir := range recents {
						target := filepath.Clean(dir)
						name := filepath.Base(target)
						active := target == curRoot
						attached := attachedSet[target]
						row := ui.Row(c.Key("recproj:"+target)).Height(36).Padding(0, 10).Gap(10).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
							Transition(theme.HoverTransition())
						hovered := row.Hovered()
						if active {
							row.Background(p.CurrentFile)
						} else if hovered {
							row.Background(p.Hover)
						}
						var actionClicked bool
						row.Children(func() {
							ui.Row(c).Width(22).Height(22).Center().Radius(5).Background(badgeBg).Children(func() {
								ui.Text(c, projectMonogram(name)).FontSize(9.5).Bold().TextColor(badgeFg)
							})
							ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
								lbl := ui.Text(c, name).FontSize(12).SingleLine().Ellipsis("…")
								if active || attached {
									lbl.Bold().TextColor(p.Text)
								} else {
									lbl.TextColor(p.Text)
								}
								ui.Text(c, target).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
							})
							if hovered {
								if !attached {
									addBtn := ui.Row(c.Key("recproj-add:"+target)).Height(22).Padding(0, 7).Center().
										Radius(4).Background(p.Accent.Alpha(0.14)).Cursor(ui.CursorPointer).
										Tooltip(a.tr("添加到当前工作区（同窗口多项目）", "Add to Current Workspace"))
									if addBtn.Hovered() {
										addBtn.Background(p.Accent.Alpha(0.24))
									}
									addBtn.Children(func() {
										ui.Text(c, a.tr("+ 加入", "+ Add")).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
									})
									if addBtn.Clicked() {
										actionClicked = true
										a.addFolderToWorkspace(target)
									}
								}
								if wincIconBtn(c, p, "recproj-nw:"+target, theme.IconOpenExternal, 22, false, false, a.tr("在新窗口中打开此项目", "Open in New Window")) {
									actionClicked = true
									a.openWorkspaceInNewWindow(target)
								}
								if !attached && a.recentRemoveButton(c, p, target) {
									actionClicked = true
								}
							} else if active {
								ui.Text(c, a.tr("✓ 主项目", "✓ Primary")).FontSize(10.5).Bold().TextColor(p.Accent)
							} else if attached {
								ui.Text(c, a.tr("✓ 已挂载", "✓ Attached")).FontSize(10.5).TextColor(p.GitAdd)
							}
						})
						row.ContextMenu(func(m *ui.Menu) {
							if !attached {
								if m.Item(a.tr("添加到当前工作区（同窗口多项目）", "Add Folder to Workspace")).Chosen() {
									a.addFolderToWorkspace(target)
								}
							} else if !active {
								if m.Item(a.tr("从当前工作区移除", "Remove from Workspace")).Chosen() {
									a.removeFolderFromWorkspace(target)
								}
							}
							if m.Item(a.tr("切换当前窗口到此项目", "Switch Window to Project")).Disabled(active).Chosen() {
								a.switchWorkspace(target)
							}
							if m.Item(a.tr("在新窗口中打开", "Open in New Window")).Chosen() {
								a.openWorkspaceInNewWindow(target)
							}
							if !attached && m.Item(a.tr("从最近项目移除", "Remove from recents")).Chosen() {
								a.forgetRecentProject(target)
							}
							m.Separator()
							if m.Item(a.tr("在访达中显示", "Reveal in Finder")).Chosen() {
								revealInOSFileManager(target)
							}
							if m.Item(a.tr("复制路径", "Copy Path")).Chosen() {
								c.WriteClipboard(target)
								a.statusMsg = a.tr("已复制 ", "Copied ") + target
							}
						})
						if row.Clicked() && !actionClicked {
							if active {
								a.projectPickerOpen = false
							} else {
								a.switchWorkspace(target)
							}
						}
					}
				})
			})

			// Workspace Quick Controls Footer
			ui.Column(c).FillWidth().Padding(6).Gap(2).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				quickItem := func(key, label, right string, fn func()) {
					r := ui.Row(c.Key(key)).Height(28).Padding(0, 10).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow)
					if r.Hovered() {
						r.Background(p.Hover)
					}
					r.Children(func() {
						ui.Text(c, label).FontSize(11.5).TextColor(p.TextMuted).Grow(1)
						if right != "" {
							ui.Text(c, right).FontSize(10.5).TextColor(p.TextDim)
						}
					})
					if r.Clicked() {
						a.projectPickerOpen = false
						fn()
					}
				}
				followRight := "已关闭"
				if a.cfg.AutoFollowTree {
					followRight = "已开启"
				}
				quickItem("pp-autofollow", "切换文件树自动跟随当前文件", followRight, func() {
					a.cfg.AutoFollowTree = !a.cfg.AutoFollowTree
					a.persistSettings()
				})
				filterRight := "隐藏"
				if a.treeFilterOpen {
					filterRight = "显示中"
				}
				quickItem("pp-filter", "切换侧栏文件名过滤条", filterRight, func() {
					a.treeFilterOpen = !a.treeFilterOpen
					if !a.treeFilterOpen {
						a.treeFilter = ""
					}
				})
				quickItem("pp-copy-path", "复制当前工作区路径", "", func() {
					c.WriteClipboard(curRoot)
					a.statusMsg = "已复制工作区路径"
				})
				quickItem("pp-reveal", "在访达中显示当前工作区", "", func() {
					revealInOSFileManager(curRoot)
				})
			})
		})
	})
}
