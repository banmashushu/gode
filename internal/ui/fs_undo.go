package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/keymap"
)

type fsUndoKind int

const (
	fsUndoMove fsUndoKind = iota
	fsUndoCreate
)

type fsMoveRecord struct {
	OldRel string
	NewRel string
	IsDir  bool
}

type fsCreateRecord struct {
	RelPath string
	SrcRel  string // non-empty when created via CopyPath so Redo can restore full directories losslessly
	IsDir   bool
	// Content stores file bytes captured when undoing a file creation so Redo
	// restores the exact previous content (capped at 2 MiB).
	Content []byte
	// AllowNonEmptyDirUndo permits undoing a copied directory (pasted/duplicated)
	// while still refusing to delete user-populated folders created via New Folder.
	AllowNonEmptyDirUndo bool
}

type fsUndoEntry struct {
	ID      uint64
	Kind    fsUndoKind
	Label   string
	Moves   []fsMoveRecord
	Creates []fsCreateRecord
}

const (
	maxFSUndoEntries   = 50
	maxFSUndoFileBytes = 2 << 20
	maxClosedTabsStack = 20
)

func (a *App) focusFileTree() {
	a.pendingFocusTree = true
	if a.activeAbs != "" {
		a.suppressAutoFocusAbs = a.activeAbs
	}
}

func (a *App) pushFSUndo(entry fsUndoEntry) uint64 {
	a.fsUndoSeq++
	entry.ID = a.fsUndoSeq
	a.fsUndoStack = append(a.fsUndoStack, entry)
	if len(a.fsUndoStack) > maxFSUndoEntries {
		a.fsUndoStack = a.fsUndoStack[len(a.fsUndoStack)-maxFSUndoEntries:]
	}
	a.fsRedoStack = nil
	a.lastFSActionAt = time.Now()
	return entry.ID
}

func (a *App) notifyUndoableFSToast(title, desc string, entryID uint64) {
	if a.win == nil {
		return
	}
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		Title:       title,
		Description: desc,
		Type:        "success",
		Timeout:     6 * time.Second,
		Action:      a.tr("撤销", "Undo"),
		OnAction: func() {
			a.undoWorkspaceFSByID(entryID)
		},
	})
}

func (a *App) notifyRedoableFSToast(title, desc string) {
	if a.win == nil {
		return
	}
	a.pendingToasts = append(a.pendingToasts, ui.Toast{
		Title:       title,
		Description: desc,
		Type:        "info",
		Timeout:     5 * time.Second,
		Action:      a.tr("重做", "Redo"),
		OnAction: func() {
			a.redoWorkspaceFS()
		},
	})
}

// renameTreeEntry moves or renames a file or directory within the workspace while
// keeping all open editor tabs, split tabs, MRU history, and expanded tree folders
// synchronized with the new path.
func (a *App) renameTreeEntry(oldRel, newRel string, isDir bool) (string, error) {
	oldRel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(oldRel)), "/")
	newRel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(newRel)), "/")
	oldAbs := a.resolveTreeAbsPath(oldRel)

	newAbs, err := a.eng.RenamePath(oldRel, newRel)
	if err != nil {
		return "", err
	}
	newAbs = filepath.Clean(newAbs)
	a.renameDocComments(oldAbs, newAbs, isDir)

	// Remap all open tabs (including nested files inside a moved/renamed folder).
	type movedTab struct {
		oldPath string
		newPath string
		tab     *editorTab
	}
	var movedTabs []movedTab
	for abs, tab := range a.tabs {
		if mapped, ok := remapMovedAbsPath(abs, oldAbs, newAbs, isDir); ok {
			movedTabs = append(movedTabs, movedTab{abs, mapped, tab})
		}
	}
	for _, mt := range movedTabs {
		delete(a.tabs, mt.oldPath)
		a.tabs[mt.newPath] = mt.tab
	}
	for i, p := range a.openOrder {
		if mapped, ok := remapMovedAbsPath(p, oldAbs, newAbs, isDir); ok {
			a.openOrder[i] = mapped
		}
	}
	for i, p := range a.tabMRU {
		if mapped, ok := remapMovedAbsPath(p, oldAbs, newAbs, isDir); ok {
			a.tabMRU[i] = mapped
		}
	}
	for i, p := range a.splitOpenOrder {
		if mapped, ok := remapMovedAbsPath(p, oldAbs, newAbs, isDir); ok {
			a.splitOpenOrder[i] = mapped
		}
	}
	if mapped, ok := remapMovedAbsPath(a.activeAbs, oldAbs, newAbs, isDir); ok {
		a.activeAbs = mapped
		// Prevent editor.View's AutoFocus on the new element key from stealing focus
		// away from the file tree while the user is moving/undoing/redoing items.
		a.suppressAutoFocusAbs = mapped
	}
	if mapped, ok := remapMovedAbsPath(a.provisionalAbs, oldAbs, newAbs, isDir); ok {
		a.provisionalAbs = mapped
	}
	if mapped, ok := remapMovedAbsPath(a.splitAbs, oldAbs, newAbs, isDir); ok {
		a.splitAbs = mapped
	}

	// Remap expanded folder keys when moving/renaming directories.
	if isDir && len(a.expandedDirs) > 0 {
		prefix := oldRel + "/"
		remapped := make(map[string]bool)
		for k, v := range a.expandedDirs {
			if k == oldRel {
				delete(a.expandedDirs, k)
				remapped[newRel] = v
			} else if strings.HasPrefix(k, prefix) {
				delete(a.expandedDirs, k)
				remapped[newRel+"/"+strings.TrimPrefix(k, prefix)] = v
			}
		}
		for k, v := range remapped {
			a.expandedDirs[k] = v
		}
	}
	return newAbs, nil
}

// canFallbackEditorFSUndo reports whether a focused editor with an empty buffer undo
// stack should transparently fall through to the global workspace FS undo stack
// (for example, immediately after accidentally dragging a folder in the file tree).
func (a *App) canFallbackEditorFSUndo(doc *engine.Document) bool {
	if doc == nil || len(a.fsUndoStack) == 0 {
		return false
	}
	if doc.Buffer != nil && doc.Buffer.CanUndo() {
		return false
	}
	if !a.lastTextUndoAt.IsZero() && time.Since(a.lastTextUndoAt) < 2*time.Second {
		return false
	}
	return !a.lastFSActionAt.IsZero() && time.Since(a.lastFSActionAt) < 60*time.Second
}

// canFallbackEditorFSRedo reports whether a focused editor with an empty buffer redo
// stack should transparently fall through to the global workspace FS redo stack.
func (a *App) canFallbackEditorFSRedo(doc *engine.Document) bool {
	if doc == nil || len(a.fsRedoStack) == 0 {
		return false
	}
	if doc.Buffer != nil && doc.Buffer.CanRedo() {
		return false
	}
	if !a.lastTextUndoAt.IsZero() && time.Since(a.lastTextUndoAt) < 2*time.Second {
		return false
	}
	return !a.lastFSActionAt.IsZero() && time.Since(a.lastFSActionAt) < 60*time.Second
}

func (a *App) undoWorkspaceFSByID(id uint64) bool {
	if len(a.fsUndoStack) == 0 {
		return false
	}
	top := a.fsUndoStack[len(a.fsUndoStack)-1]
	if id != 0 && top.ID != id {
		return false
	}
	return a.undoWorkspaceFS()
}

// undoWorkspaceFS reverses the most recent workspace file/folder move, rename,
// creation, or copy-paste operation and pushes it onto the redo stack (⇧⌘Z).
func (a *App) undoWorkspaceFS() bool {
	if a.eng == nil || len(a.fsUndoStack) == 0 {
		return false
	}
	entry := a.fsUndoStack[len(a.fsUndoStack)-1]
	a.fsUndoStack = a.fsUndoStack[:len(a.fsUndoStack)-1]

	switch entry.Kind {
	case fsUndoMove:
		// Pre-validate every reverse move so we never leave a partial undo on conflict.
		for i := len(entry.Moves) - 1; i >= 0; i-- {
			m := entry.Moves[i]
			curAbs := a.resolveTreeAbsPath(m.NewRel)
			origAbs := a.resolveTreeAbsPath(m.OldRel)
			if _, err := os.Lstat(curAbs); err != nil {
				msg := fmt.Sprintf(a.tr("无法撤销「%s」：找不到 %s", "Cannot undo %q: %s no longer exists"), entry.Label, m.NewRel)
				a.statusMsg = msg
				a.notifyToast(a.tr("撤销失败", "Undo Failed"), msg, "warning")
				return false
			}
			if _, err := os.Lstat(origAbs); err == nil {
				msg := fmt.Sprintf(a.tr("无法撤销「%s」：原路径 %s 已存在", "Cannot undo %q: %s already exists"), entry.Label, m.OldRel)
				a.statusMsg = msg
				a.notifyToast(a.tr("撤销失败", "Undo Failed"), msg, "warning")
				return false
			}
		}
		var revealRel string
		for i := len(entry.Moves) - 1; i >= 0; i-- {
			m := entry.Moves[i]
			if _, err := a.renameTreeEntry(m.NewRel, m.OldRel, m.IsDir); err != nil {
				a.statusMsg = a.tr("撤销失败: ", "Undo failed: ") + err.Error()
				a.notifyToast(a.tr("撤销失败", "Undo Failed"), err.Error(), "error")
				return false
			}
			revealRel = m.OldRel
		}
		a.fsRedoStack = append(a.fsRedoStack, entry)
		a.lastFSActionAt = time.Now()
		invalidateTreeModTimeCache()
		a.refreshFiles()
		a.refreshGit()
		if revealRel != "" {
			a.revealFileInTree(revealRel)
		}
		msg := fmt.Sprintf(a.tr("已撤销：%s（%s 可重做）", "Undone: %s (%s to redo)"), entry.Label, keymap.DisplayStroke("⇧⌘Z"))
		a.statusMsg = msg
		a.notifyRedoableFSToast(a.tr("已撤销文件操作", "Undone File Operation"), entry.Label)
		return true

	case fsUndoCreate:
		// Validate safety before removing created items: never destroy modified files
		// or user-populated directories created by "New Folder".
		for i := range entry.Creates {
			rec := &entry.Creates[i]
			abs := a.resolveTreeAbsPath(rec.RelPath)
			info, err := os.Lstat(abs)
			if err != nil {
				msg := fmt.Sprintf(a.tr("无法撤销「%s」：找不到 %s", "Cannot undo %q: %s no longer exists"), entry.Label, rec.RelPath)
				a.statusMsg = msg
				a.notifyToast(a.tr("撤销失败", "Undo Failed"), msg, "warning")
				return false
			}
			if info.IsDir() {
				if !rec.AllowNonEmptyDirUndo {
					if ents, rErr := os.ReadDir(abs); rErr == nil && len(ents) > 0 {
						msg := fmt.Sprintf(a.tr("目录 %s 已包含文件，已取消撤销以防丢失数据", "Folder %s is not empty; skipped undo to protect files"), rec.RelPath)
						a.statusMsg = msg
						a.notifyToast(a.tr("已取消撤销", "Undo Skipped"), msg, "warning")
						return false
					}
				}
			} else {
				if tab, ok := a.tabs[filepath.Clean(abs)]; ok && tab.doc != nil && tab.doc.Buffer != nil && tab.doc.Buffer.Modified() {
					msg := fmt.Sprintf(a.tr("文件 %s 有未保存修改，已取消撤销", "File %s has unsaved edits; skipped undo"), rec.RelPath)
					a.statusMsg = msg
					a.notifyToast(a.tr("已取消撤销", "Undo Skipped"), msg, "warning")
					return false
				}
				if info.Size() <= maxFSUndoFileBytes {
					if data, rErr := os.ReadFile(abs); rErr == nil {
						rec.Content = data
					}
				}
			}
		}
		for i := len(entry.Creates) - 1; i >= 0; i-- {
			rec := entry.Creates[i]
			abs := filepath.Clean(a.resolveTreeAbsPath(rec.RelPath))
			prefix := abs + string(os.PathSeparator)
			var toClose []string
			for openAbs := range a.tabs {
				if openAbs == abs || strings.HasPrefix(openAbs, prefix) {
					toClose = append(toClose, openAbs)
				}
			}
			for _, openAbs := range toClose {
				a.closeTab(openAbs)
			}
			if err := a.eng.DeletePath(rec.RelPath); err != nil {
				a.statusMsg = a.tr("撤销失败: ", "Undo failed: ") + err.Error()
				a.notifyToast(a.tr("撤销失败", "Undo Failed"), err.Error(), "error")
				return false
			}
		}
		a.fsRedoStack = append(a.fsRedoStack, entry)
		a.lastFSActionAt = time.Now()
		invalidateTreeModTimeCache()
		a.refreshFiles()
		a.refreshGit()
		msg := fmt.Sprintf(a.tr("已撤销：%s（%s 可重做）", "Undone: %s (%s to redo)"), entry.Label, keymap.DisplayStroke("⇧⌘Z"))
		a.statusMsg = msg
		a.notifyRedoableFSToast(a.tr("已撤销文件操作", "Undone File Operation"), entry.Label)
		return true
	}
	return false
}

// redoWorkspaceFS re-applies the most recently undone workspace file/folder
// operation (⇧⌘Z / Ctrl+Shift+Z / Ctrl+Y).
func (a *App) redoWorkspaceFS() bool {
	if a.eng == nil || len(a.fsRedoStack) == 0 {
		return false
	}
	entry := a.fsRedoStack[len(a.fsRedoStack)-1]
	a.fsRedoStack = a.fsRedoStack[:len(a.fsRedoStack)-1]

	switch entry.Kind {
	case fsUndoMove:
		for _, m := range entry.Moves {
			origAbs := a.resolveTreeAbsPath(m.OldRel)
			dstAbs := a.resolveTreeAbsPath(m.NewRel)
			if _, err := os.Lstat(origAbs); err != nil {
				msg := fmt.Sprintf(a.tr("无法重做「%s」：找不到 %s", "Cannot redo %q: %s no longer exists"), entry.Label, m.OldRel)
				a.statusMsg = msg
				a.notifyToast(a.tr("重做失败", "Redo Failed"), msg, "warning")
				return false
			}
			if _, err := os.Lstat(dstAbs); err == nil {
				msg := fmt.Sprintf(a.tr("无法重做「%s」：目标 %s 已存在", "Cannot redo %q: %s already exists"), entry.Label, m.NewRel)
				a.statusMsg = msg
				a.notifyToast(a.tr("重做失败", "Redo Failed"), msg, "warning")
				return false
			}
		}
		var revealRel string
		for _, m := range entry.Moves {
			if _, err := a.renameTreeEntry(m.OldRel, m.NewRel, m.IsDir); err != nil {
				a.statusMsg = a.tr("重做失败: ", "Redo failed: ") + err.Error()
				a.notifyToast(a.tr("重做失败", "Redo Failed"), err.Error(), "error")
				return false
			}
			revealRel = m.NewRel
		}
		a.fsUndoStack = append(a.fsUndoStack, entry)
		a.lastFSActionAt = time.Now()
		invalidateTreeModTimeCache()
		a.refreshFiles()
		a.refreshGit()
		if revealRel != "" {
			a.revealFileInTree(revealRel)
		}
		msg := fmt.Sprintf(a.tr("已重做：%s", "Redone: %s"), entry.Label)
		a.statusMsg = msg
		a.notifyUndoableFSToast(a.tr("已重做文件操作", "Redone File Operation"), entry.Label, entry.ID)
		return true

	case fsUndoCreate:
		var revealRel string
		for _, rec := range entry.Creates {
			if rec.IsDir {
				if rec.SrcRel != "" {
					if _, err := a.eng.CopyPath(rec.SrcRel, rec.RelPath); err == nil {
						revealRel = rec.RelPath
						continue
					}
				}
				if _, err := a.eng.CreateDir(rec.RelPath); err != nil {
					a.statusMsg = a.tr("重做失败: ", "Redo failed: ") + err.Error()
					a.notifyToast(a.tr("重做失败", "Redo Failed"), err.Error(), "error")
					return false
				}
			} else {
				abs, err := a.eng.CreateFile(rec.RelPath)
				if err != nil {
					a.statusMsg = a.tr("重做失败: ", "Redo failed: ") + err.Error()
					a.notifyToast(a.tr("重做失败", "Redo Failed"), err.Error(), "error")
					return false
				}
				if len(rec.Content) > 0 {
					_ = os.WriteFile(abs, rec.Content, 0o644)
				}
			}
			revealRel = rec.RelPath
		}
		a.fsUndoStack = append(a.fsUndoStack, entry)
		a.lastFSActionAt = time.Now()
		invalidateTreeModTimeCache()
		a.refreshFiles()
		a.refreshGit()
		if revealRel != "" {
			a.revealFileInTree(revealRel)
		}
		msg := fmt.Sprintf(a.tr("已重做：%s", "Redone: %s"), entry.Label)
		a.statusMsg = msg
		a.notifyUndoableFSToast(a.tr("已重做文件操作", "Redone File Operation"), entry.Label, entry.ID)
		return true
	}
	return false
}

// --- File Tree Clipboard (⌘C / ⌘X / ⌘V / ⌘D) ---

func (a *App) isTreeCutPath(relPath string) bool {
	if !a.treeClipCut || len(a.treeClipPaths) == 0 {
		return false
	}
	clean := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(relPath)), "/")
	return slices.Contains(a.treeClipPaths, clean)
}

func (a *App) copyTreeSelection(c *ui.Context, targets []string) {
	if len(targets) == 0 {
		return
	}
	clean := make([]string, 0, len(targets))
	for _, t := range targets {
		t = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(t)), "/")
		if t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return
	}
	a.treeClipPaths = clean
	a.treeClipCut = false
	if c != nil {
		c.WriteClipboard(strings.Join(clean, "\n"))
	}
	a.statusMsg = fmt.Sprintf(a.tr("已复制 %d 项（在目标目录按 %s 可粘贴复制）", "Copied %d item(s) (%s in target folder to paste)"), len(clean), keymap.DisplayStroke("⌘V"))
}

func (a *App) cutTreeSelection(targets []string) {
	if len(targets) == 0 {
		return
	}
	clean := make([]string, 0, len(targets))
	for _, t := range targets {
		t = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(t)), "/")
		if t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return
	}
	a.treeClipPaths = clean
	a.treeClipCut = true
	a.statusMsg = fmt.Sprintf(a.tr("已剪切 %d 项（在目标目录按 %s 移动，Esc 取消）", "Cut %d item(s) (%s in target folder to move, Esc to cancel)"), len(clean), keymap.DisplayStroke("⌘V"))
}

func (a *App) clearTreeClipboard() {
	a.treeClipPaths = nil
	a.treeClipCut = false
}

func (a *App) uniqueCopyRelPath(srcRel, dstDir string, isDir bool) string {
	srcRel = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(srcRel)), "/")
	dstDir = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(dstDir)), "/")
	base := filepath.Base(srcRel)
	join := func(name string) string {
		if dstDir == "" {
			return name
		}
		return dstDir + "/" + name
	}
	// If destination doesn't exist yet (copying into another folder), keep the exact name.
	cand := join(base)
	if _, err := os.Lstat(a.resolveTreeAbsPath(cand)); os.IsNotExist(err) {
		return cand
	}
	ext := ""
	stem := base
	if !isDir {
		ext = filepath.Ext(base)
		stem = strings.TrimSuffix(base, ext)
	}
	for i := 1; i <= 99; i++ {
		suffix := "_copy"
		if i > 1 {
			suffix = fmt.Sprintf("_copy%d", i)
		}
		cand = join(stem + suffix + ext)
		if _, err := os.Lstat(a.resolveTreeAbsPath(cand)); os.IsNotExist(err) {
			return cand
		}
	}
	return join(fmt.Sprintf("%s_copy_%d%s", stem, time.Now().Unix()%10000, ext))
}

func (a *App) pasteTreeClipboard(dstDir string) {
	if a.eng == nil || len(a.treeClipPaths) == 0 {
		return
	}
	dstDir = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(dstDir)), "/")
	paths := append([]string(nil), a.treeClipPaths...)
	isCut := a.treeClipCut

	if isCut {
		entries := make([]treeDragEntry, 0, len(paths))
		for _, rel := range paths {
			info, err := os.Lstat(a.resolveTreeAbsPath(rel))
			if err != nil {
				continue
			}
			entries = append(entries, treeDragEntry{RelPath: rel, IsDir: info.IsDir()})
		}
		if len(entries) == 0 {
			a.clearTreeClipboard()
			return
		}
		item := treeDragItem{
			RelPath: entries[0].RelPath,
			IsDir:   entries[0].IsDir,
			Items:   entries,
		}
		a.clearTreeClipboard()
		a.moveTreeItemToDir(item, dstDir)
		return
	}

	var created []fsCreateRecord
	var errs []string
	for _, srcRel := range paths {
		info, err := os.Lstat(a.resolveTreeAbsPath(srcRel))
		if err != nil {
			errs = append(errs, filepath.Base(srcRel)+": "+err.Error())
			continue
		}
		dstRel := a.uniqueCopyRelPath(srcRel, dstDir, info.IsDir())
		if _, err := a.eng.CopyPath(srcRel, dstRel); err != nil {
			errs = append(errs, filepath.Base(srcRel)+": "+err.Error())
			continue
		}
		created = append(created, fsCreateRecord{
			RelPath:              dstRel,
			SrcRel:               srcRel,
			IsDir:                info.IsDir(),
			AllowNonEmptyDirUndo: true,
		})
	}
	if len(created) == 0 {
		if len(errs) > 0 {
			a.statusMsg = a.tr("粘贴失败: ", "Paste failed: ") + strings.Join(errs, "; ")
			a.notifyToast(a.tr("粘贴失败", "Paste Failed"), strings.Join(errs, "; "), "error")
		}
		return
	}
	label := fmt.Sprintf(a.tr("粘贴 %s", "Paste %s"), filepath.Base(created[0].RelPath))
	if len(created) > 1 {
		label = fmt.Sprintf(a.tr("粘贴 %d 项", "Paste %d items"), len(created))
	}
	entryID := a.pushFSUndo(fsUndoEntry{
		Kind:    fsUndoCreate,
		Label:   label,
		Creates: created,
	})
	if dstDir != "" {
		a.expandAncestors(dstDir + "/_")
		a.expandedDirs[dstDir] = true
	}
	invalidateTreeModTimeCache()
	a.refreshFiles()
	a.refreshGit()
	a.revealFileInTree(created[len(created)-1].RelPath)
	a.focusFileTree()
	a.statusMsg = label
	a.notifyUndoableFSToast(a.tr("粘贴完成", "Pasted"), label, entryID)
}

func (a *App) duplicateTreePath(relPath string) {
	if a.eng == nil || strings.TrimSpace(relPath) == "" {
		return
	}
	relPath = strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(relPath)), "/")
	info, err := os.Lstat(a.resolveTreeAbsPath(relPath))
	if err != nil {
		a.statusMsg = a.tr("创建副本失败: ", "Duplicate failed: ") + err.Error()
		return
	}
	parent := filepath.ToSlash(filepath.Dir(relPath))
	if parent == "." {
		parent = ""
	}
	dstRel := a.uniqueCopyRelPath(relPath, parent, info.IsDir())
	dupAbs, err := a.eng.CopyPath(relPath, dstRel)
	if err != nil {
		a.statusMsg = a.tr("创建副本失败: ", "Duplicate failed: ") + err.Error()
		a.notifyToast(a.tr("创建副本失败", "Duplicate Failed"), err.Error(), "error")
		return
	}
	label := fmt.Sprintf(a.tr("创建副本 %s", "Duplicate %s"), filepath.Base(dstRel))
	entryID := a.pushFSUndo(fsUndoEntry{
		Kind:  fsUndoCreate,
		Label: label,
		Creates: []fsCreateRecord{{
			RelPath:              dstRel,
			SrcRel:               relPath,
			IsDir:                info.IsDir(),
			AllowNonEmptyDirUndo: true,
		}},
	})
	invalidateTreeModTimeCache()
	a.refreshFiles()
	a.refreshGit()
	if !info.IsDir() {
		a.openFileTab(dupAbs)
	}
	a.revealFileInTree(dstRel)
	a.statusMsg = label
	a.notifyUndoableFSToast(a.tr("已创建副本", "Duplicated"), dstRel, entryID)
}

// --- Global Editor Convenience Shortcuts (⇧⌘S Save All, ⌥⇧⌘T Reopen Closed Tab) ---

func (a *App) recordClosedTab(absPath string) {
	clean := filepath.Clean(strings.TrimSpace(absPath))
	if clean == "" || clean == "." {
		return
	}
	out := make([]string, 0, len(a.closedTabs)+1)
	for _, p := range a.closedTabs {
		if p != clean {
			out = append(out, p)
		}
	}
	out = append(out, clean)
	if len(out) > maxClosedTabsStack {
		out = out[len(out)-maxClosedTabsStack:]
	}
	a.closedTabs = out
}

func (a *App) reopenLastClosedTab() bool {
	for len(a.closedTabs) > 0 {
		last := a.closedTabs[len(a.closedTabs)-1]
		a.closedTabs = a.closedTabs[:len(a.closedTabs)-1]
		if _, err := os.Stat(last); err != nil {
			continue
		}
		a.openFileTab(last)
		a.statusMsg = a.tr("已重新打开 ", "Reopened ") + filepath.Base(last)
		return true
	}
	return false
}

func (a *App) saveAllTabs() {
	if a.eng == nil {
		return
	}
	saved := 0
	queued := 0
	var firstErr error
	for _, abs := range a.openOrder {
		tab := a.tabs[abs]
		if !tab.modified() {
			continue
		}
		if tab.surface != nil {
			if tab.surface.hasPageDraft() {
				if firstErr == nil {
					firstErr = fmt.Errorf("%s · %w", tab.doc.RelPath, a.pageInputPending())
				}
				continue
			}
			a.saveFileEditor(tab, "", false)
			queued++
			continue
		}
		if err := a.eng.SaveFile(context.Background(), tab.doc.AbsPath); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		saved++
	}
	if firstErr != nil {
		a.statusMsg = a.tr("保存全部失败: ", "Save all failed: ") + firstErr.Error()
		a.notifyToast(a.tr("保存全部失败", "Save All Failed"), firstErr.Error(), "error")
		return
	}
	if saved > 0 {
		a.requestFilesRefresh()
		a.refreshGit()
		a.statusMsg = fmt.Sprintf(a.tr("已保存 %d 个修改的文件", "Saved %d modified file(s)"), saved)
	} else if queued == 0 {
		a.statusMsg = a.tr("所有已打开文件均已保存", "All open files are already saved")
	}
}
