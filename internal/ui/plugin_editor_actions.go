package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gode/internal/engine"
	"gode/internal/plugins"
	gp "gode/pkg/godeplugin"
)

func (a *App) fileEditorEmitter(t *editorTab, pane int) nativeSurfaceEmitter {
	return func(id, typ string, payload json.RawMessage) { a.fileEditorEvent(t, pane, id, typ, payload) }
}

func (a *App) failFileEditorAction(t *editorTab, err error) {
	if t.surface != nil {
		t.surface.request = nil
	}
	a.fileEditorNotice(t, err)
}

func (a *App) fileEditorUnavailable() error {
	return errors.New(a.tr("编辑器已断开，请检查恢复副本。", "Editor disconnected. Review the recovery copy."))
}

func (a *App) pageInputPending() error {
	return errors.New(a.tr("插件页面仍有未提交的输入。请先在页面中确认或取消输入。", "Finish or cancel the pending input in the plugin page first."))
}

// Check authority both before serialization and again at the filesystem
// publication point. The disk operation runs on the worker, never in a frame.
func writeFileEditor(ctx context.Context, s *plugins.EditorSession, f *engine.EditorFile, purpose string, commit func([]byte) error) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	f.SetCommitCheck(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.Alive() {
			return errors.New("editor authorization expired")
		}
		return nil
	})
	defer f.SetCommitCheck(nil)
	return s.Write(ctx, purpose, commit)
}

// A single worker owns the transition through event -> backup -> refreshed
// views. The next event cannot overtake it. Pending input remains in the
// native control until the matching acknowledgement is handled on the UI.
func (a *App) fileEditorEvent(t *editorTab, pane int, node, typ string, payload json.RawMessage) {
	e := t.surface
	if e == nil {
		return
	}
	v := &e.views[pane]
	if e.busy || !e.session.Alive() || v.tree.Root == nil || e.refreshFailed {
		err := a.fileEditorUnavailable()
		v.controls.Resolve(node, err)
		a.failFileEditorAction(t, err)
		return
	}
	req := gp.EventRequest{ViewID: v.id, BaseRevision: v.tree.Revision, ViewVersion: v.tree.ViewVersion, NodeID: node, Type: typ, Payload: payload}
	s, f, old, saved := e.session, e.file, e.state, e.saved
	initiating := v.tree
	picker := a.surfacePicker()
	for i := range e.views {
		e.views[i].controls.pager.suspend()
		e.views[i].controls.suspendCanvases()
		e.views[i].controls.suspendBitmaps()
	}
	ids := [2]string{e.views[0].id, e.views[1].id}
	provider, version := e.plugin.QualifiedID(), e.plugin.Version
	e.busy = true
	viewOnly := typ == "select" || typ == "grid.sort" || typ == "grid.filter" || gp.IsViewOnlyWidgetEvent(typ) || gp.IsReadOnlyEvent(v.tree.Root, req, e.readOnly)
	e.editing = !viewOnly
	e.problem = ""
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		res, err := s.Event(ctx, req)
		cancel()
		var picked *plugins.PickedFile
		var serviceErr error
		if err == nil && len(res.RequestedEffects()) > 0 {
			pluginID := s.Ref().PluginID
			picked, serviceErr = s.RunEffectsWithHandlers(e.ctx, res.OpID, plugins.EffectHandlers{
				Pick: picker,
				Action: func(_ context.Context, params gp.ActionExecuteParams) error {
					a.postUI(func() {
						if t.surface != e || e.session != s {
							return
						}
						a.executePluginAction(pluginID, params)
					})
					return nil
				},
			})
			res.Refresh = "view"
		}
		var trees [2]gp.ViewResult
		var backupErr, refreshErr error
		var backupTime time.Time
		changed := err == nil && res.StateID != old.StateID
		if changed {
			if res.StateID == saved {
				backupErr = f.DiscardBackup()
			} else {
				var committed bool
				committed, backupErr = writeFileEditor(e.ctx, s, f, "backup", func(data []byte) error {
					return f.Backup(data, provider, version, res.StateID)
				})
				if committed {
					backupTime = time.Now()
				}
			}
		}
		if err == nil {
			for i, id := range ids {
				if id == "" || !changed && (i != pane || res.Refresh == "none" && res.ViewVersion <= req.ViewVersion) {
					continue
				}
				if i == pane && res.Refresh == "data" && res.ViewVersion <= req.ViewVersion && gp.HasGrid(initiating.Root) && !gp.HasCanvas(initiating.Root) && !gp.HasBitmap(initiating.Root) {
					trees[i] = initiating
					trees[i].Revision = res.Revision
					continue
				}
				trees[i], refreshErr = s.View(e.ctx, id)
				if refreshErr != nil {
					break
				}
			}
		}
		a.postUI(func() {
			if t.surface != e || e.session != s {
				return
			}
			e.busy, e.editing = false, false
			if err == nil && !s.Alive() {
				// A confirmed change may already have a durable recovery
				// copy, but the dead process must not publish another view.
				if changed {
					e.state = res.State
					e.backupTime = backupTime
				}
				err = a.fileEditorUnavailable()
			}
			v.controls.Resolve(node, err)
			if err != nil {
				if !viewOnly && !s.Alive() && !changed {
					e.uncertain = true
				}
				var rpc *gp.RPCError
				if errors.As(err, &rpc) && rpc.Code == gp.CodeStale && (typ == "canvas.dragEnd" || gp.IsCanvasReadOnlyEvent(typ) || gp.IsBitmapReadOnlyEvent(typ)) {
					// Automatically re-pull authoritative views and canvas scene after CodeStale
					// without replaying the rejected mutation (H3).
					e.refreshRequested = true
				}
				a.failFileEditorAction(t, err)
				return
			}
			e.state = res.State
			if changed && backupErr == nil {
				e.backupTime = backupTime
			}
			if refreshErr != nil {
				e.refreshFailed = true
				a.failFileEditorAction(t, errors.Join(backupErr, refreshErr))
				return
			}
			for i, tree := range trees {
				if tree.Root != nil && e.views[i].id == ids[i] {
					e.views[i].updateTree(tree, e.readOnly)
				}
			}
			if backupErr != nil {
				a.fileEditorNotice(t, fmt.Errorf(a.tr("恢复副本未更新，建议立即保存。%w", "Recovery copy was not updated. Save now. %w"), backupErr))
			}
			if serviceErr != nil {
				a.fileEditorNotice(t, serviceErr)
			}
			a.surfacePickerResult(picked)
			a.continueFileEditorAction(t)
			a.ensureSplitFileEditor(t)
		})
	}()
}

// Save, Save All, Save & Close and history actions follow the same path.
// Flush can submit a single field per turn. A failed validation ends this
// request without discarding the draft or closing the tab.
func (a *App) saveFileEditor(t *editorTab, path string, closeAfter bool) {
	e := t.surface
	if e == nil || e.session == nil || e.recovery != nil {
		return
	}
	if e.request != nil {
		if e.request.path == path && e.request.history == "" && closeAfter {
			e.request.closeAfter = true
		}
		return
	}
	e.request = &fileEditorAction{path: path, closeAfter: closeAfter}
	a.continueFileEditorAction(t)
}

func (a *App) fileEditorHistory(t *editorTab, pane int, typ string) {
	e := t.surface
	if e == nil || e.session == nil || e.recovery != nil || e.request != nil || (typ != "undo" && typ != "redo") {
		return
	}
	e.request = &fileEditorAction{history: typ, pane: pane}
	a.continueFileEditorAction(t)
}

func (a *App) continueFileEditorAction(t *editorTab) {
	e := t.surface
	if e == nil || e.busy || e.request == nil {
		return
	}
	// A page draft is not part of the serializable model yet. Neither a
	// clean model nor a previous backup authorizes closing over that input.
	if e.hasPageDraft() {
		a.failFileEditorAction(t, a.pageInputPending())
		return
	}
	if !e.session.Alive() || e.refreshFailed && e.request.path == "" {
		a.failFileEditorAction(t, a.fileEditorUnavailable())
		return
	}
	if e.readOnly {
		a.failFileEditorAction(t, errors.New(a.tr("此文件以只读模式打开。", "This file is open read-only.")))
		return
	}
	for i := range e.views {
		// A failed refresh leaves the model usable for an explicit export
		// of acknowledged changes only. Do not apply stale draft events.
		if e.refreshFailed {
			break
		}
		pending, err := e.views[i].controls.Flush(a.fileEditorEmitter(t, i))
		if err != nil {
			a.failFileEditorAction(t, err)
			return
		}
		if pending {
			return
		}
	}
	request := *e.request
	e.request = nil
	if request.history != "" {
		if request.history == "undo" && e.state.CanUndo || request.history == "redo" && e.state.CanRedo {
			a.fileEditorEvent(t, request.pane, "", request.history, nil)
		}
		return
	}
	if request.path == "" {
		if e.conflict {
			a.failFileEditorAction(t, engine.ErrEditorFileConflict)
			return
		}
		if !e.modified() {
			if request.closeAfter {
				a.closeTab(t.doc.AbsPath)
			}
			return
		}
	}
	e.busy = true
	e.problem = ""
	s, f, stateID := e.session, e.file, e.state.StateID
	go func() {
		purpose, commit := "save", f.Save
		if request.path != "" {
			purpose = "copy"
			commit = func(data []byte) error { return f.SaveCopy(request.path, data) }
		}
		committed, err := writeFileEditor(e.ctx, s, f, purpose, commit)
		a.postUI(func() {
			if t.surface != e || e.session != s {
				return
			}
			e.busy = false
			if !committed {
				a.failFileEditorAction(t, err)
				return
			}
			if request.path == "" {
				e.saved = stateID
				e.backupTime = time.Time{}
				e.conflict = false
				a.markManifestDirtyIfApplicable(t.doc.AbsPath)
				a.statusMsg = a.tr("已保存 ", "Saved ") + t.doc.RelPath
			} else {
				a.statusMsg = a.tr("已另存副本 ", "Saved a copy to ") + request.path
			}
			if a.win != nil {
				a.requestFilesRefresh()
				a.scheduleGitRefreshFromWatcher()
			}
			if err != nil {
				a.fileEditorNotice(t, fmt.Errorf(a.tr("文件已写入，插件未确认结果。%w", "File written. Plugin acknowledgement unavailable. %w"), err))
			}
			if request.closeAfter && !t.modified() {
				a.closeTab(t.doc.AbsPath)
				return
			}
			a.continueFileEditorAction(t)
		})
	}()
}

func (a *App) discardFileEditor(t *editorTab, closeAfter bool) {
	e := t.surface
	if e == nil {
		return
	}
	if e.busy {
		a.fileEditorNotice(t, errors.New(a.tr("请稍候，当前操作尚未完成。", "Wait for the current operation to finish.")))
		return
	}
	if e.file != nil && !e.readOnly {
		if err := e.file.DiscardBackup(); err != nil {
			a.fileEditorNotice(t, err)
			return
		}
	} else if e.recovery != nil {
		if err := a.eng.DiscardEditorRecovery(t.doc, e.recovery); err != nil {
			a.fileEditorNotice(t, err)
			return
		}
	}
	t.editorRecovery = nil
	a.releaseFileEditor(t, "discard")
	if closeAfter {
		a.requestCloseTab(t.doc.AbsPath)
	}
}

// Retry is a pure read. It cannot repeat the operation that invalidated
// these controls. Keep the previous tree and local drafts on any failure.
func (a *App) retryFileEditorView(t *editorTab) {
	if t.surface != nil && t.surface.refreshFailed {
		a.reloadSurfaceViews(t)
	}
}
func (a *App) reloadSurfaceViews(t *editorTab) {
	e := t.surface
	if e == nil || e.busy || !e.session.Alive() {
		return
	}
	e.busy = true
	s, ids := e.session, [2]string{e.views[0].id, e.views[1].id}
	go func() {
		var trees [2]gp.ViewResult
		var err error
		for i, id := range ids {
			if id == "" {
				continue
			}
			trees[i], err = s.View(e.ctx, id)
			if err != nil {
				break
			}
		}
		a.postUI(func() {
			if t.surface != e || e.session != s {
				return
			}
			e.busy = false
			if err == nil && !s.Alive() {
				err = a.fileEditorUnavailable()
			}
			if err != nil {
				a.failFileEditorAction(t, err)
				return
			}
			e.problem = ""
			e.refreshFailed = false
			for i, tree := range trees {
				if tree.Root != nil && e.views[i].id == ids[i] {
					e.views[i].updateTree(tree, e.readOnly)
				}
			}
			a.continueFileEditorAction(t)
		})
	}()
}
