package ui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/plugins"
	"gode/internal/pluginweb"
	gp "gode/pkg/godeplugin"
)

// The file tab owns the document. Split panes attach views, never another
// writable model. Fields below are UI-thread only. Workers capture immutable
// requests and publish only if the originating tab still owns the session.
type fileEditor struct {
	reloading        bool
	refreshRequested bool
	plugin           plugins.Registration[gp.EditorContribution]
	file             *engine.EditorFile
	session          *plugins.EditorSession
	ctx              context.Context
	cancel           context.CancelFunc

	state       gp.State
	saved       string
	views       [2]fileEditorView
	splitSerial uint64
	request     *fileEditorAction

	readOnly      bool
	busy          bool
	editing       bool
	uncertain     bool
	conflict      bool
	checking      bool
	refreshFailed bool
	recovery      *engine.EditorRecovery
	backupTime    time.Time
	problem       string
}

type fileEditorView struct {
	memory   *pluginweb.ViewMemory
	web      *webMount
	id       string
	tree     gp.ViewResult
	controls nativeSurfaceView
}

type fileEditorAction struct {
	path       string
	closeAfter bool
	history    string
	pane       int
}

func (t *editorTab) modified() bool {
	if t == nil || t.doc == nil {
		return false
	}
	return t.surface.modified() || t.doc.Buffer != nil && t.doc.Buffer.Modified()
}

func (e *fileEditor) modified() bool {
	return e != nil && (e.editing || e.uncertain || e.state.StateID != e.saved || e.hasNativeDraft() || e.hasPageDraft())
}

func (e *fileEditor) hasPageDraft() bool {
	return e.views[0].pageDraft() || e.views[1].pageDraft()
}

func (e *fileEditor) hasNativeDraft() bool {
	return e.views[0].controls.Dirty() || e.views[1].controls.Dirty()
}

func (e *fileEditor) hasRefreshBlockingDraft() bool {
	return e.views[0].controls.BlocksRefresh() || e.views[1].controls.BlocksRefresh()
}

func (e *fileEditor) canUndo() bool {
	// A draft will be submitted before undo. A restored dirty snapshot
	// alone does not give the replacement process a history entry.
	return !e.busy && (e.state.CanUndo || e.hasNativeDraft())
}

func (a *App) sourceLocked(path string) bool {
	t := a.tabs[path]
	return t != nil && t.surface != nil || a.eng != nil && a.eng.EditorFileOwned(path)
}

func (a *App) restoreEditorDefaults(sess *config.WorkspaceSession) {
	a.plugins.editorDefaults = nil
	if sess != nil {
		a.plugins.editorDefaults = maps.Clone(sess.EditorDefaults)
	}
}

func (a *App) resolveEditor(path, explicit string) (plugins.Registration[gp.EditorContribution], error) {
	return a.plugins.mgr.Registry().ResolveEditor(path, plugins.EditorSelection{
		Explicit: explicit, Workspace: a.plugins.editorDefaults, User: a.cfg.Plugins.EditorDefaults,
	})
}

func (a *App) fileEditorNotice(t *editorTab, err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	if t != nil && t.surface != nil {
		t.surface.problem = msg
		if errors.Is(err, engine.ErrEditorFileConflict) {
			t.surface.conflict = true
		}
	}
	a.statusMsg = msg
	// A plugin error may echo a field value. Keep it out of the IDE log.
	a.notifyToastSilentLog(a.tr("文件编辑器", "File editor"), msg, "warning")
}

// The first explicit open (including session restore) makes this choice.
// Never grant a file to a plugin merely by browsing provisional tabs.
func (a *App) maybeOpenFileEditor(t *editorTab) {
	// Startup can restore tabs before a window exists to receive replies.
	// Defer the choice to the first visible frame in that case.
	if a.win == nil && a.testPostUIHook == nil {
		return
	}
	if t == nil || t.doc == nil || t.editorChosen || t.surface != nil || a.plugins.mgr == nil ||
		t.doc.AbsPath == a.provisionalAbs || t.doc.ExternalReadOnly || t.doc.VirtualURI != "" {
		return
	}
	t.editorChosen = true
	if t.modified() {
		return
	}
	p, err := a.resolveEditor(t.doc.AbsPath, "")
	if err != nil {
		a.fileEditorNotice(t, err)
	}
	if p.ID != "" {
		a.beginFileEditor(t, p, false)
	} else {
		a.findEditorRecovery(t)
	}
}

// Reopening a file after a crash must also find backups from a one-off
// "Open With", or from a provider that has since been removed. Discovery
// never starts a process, acquires a write lease or sends out data.
func (a *App) findEditorRecovery(t *editorTab) {
	if a.eng == nil || a.win == nil && a.testPostUIHook == nil {
		return
	}
	eng, doc := a.eng, t.doc
	go func() {
		rec, err := eng.EditorRecovery(doc)
		if rec == nil || err != nil {
			return
		}
		a.postUI(func() {
			if a.eng == eng && a.tabs[doc.AbsPath] == t && t.surface == nil && !eng.EditorFileOwned(doc.AbsPath) {
				t.editorRecovery = rec
			}
		})
	}()
}

func (a *App) editorSuffix(path string) string {
	suffix := strings.ToLower(filepath.Ext(path))
	name := strings.ToLower(filepath.Base(path))
	for _, p := range a.plugins.mgr.Registry().MatchEditors(path) {
		for _, s := range p.Value.Extensions {
			if len(s) > len(suffix) && strings.HasSuffix(name, s) {
				suffix = s
			}
		}
	}
	return suffix
}

func (a *App) chooseFileEditor(path, id string, readOnly bool, scope string) {
	if a.plugins.mgr == nil {
		return
	}
	p, err := a.resolveEditor(path, id)
	if err != nil {
		a.fileEditorNotice(nil, err)
		return
	}
	t, err := a.ensureTabWithMode(path, p.Value.Source == "bytes")
	if err != nil {
		a.fileEditorNotice(nil, err)
		return
	}
	t.editorChosen = true
	a.openFileTab(t.doc.AbsPath)
	if t.surface.modified() || t.surface != nil && t.surface.busy || p.ID != "" && t.doc.Buffer.Modified() {
		a.fileEditorNotice(t, errors.New(a.tr("请先结束当前操作，保存或放弃修改后再切换编辑器。", "Finish the current operation and save or discard changes before switching editors.")))
		return
	}
	if p.ID != "" {
		if _, _, err = a.plugins.mgr.EditorAccess(p.ExtensionRef, path, readOnly); err != nil {
			a.fileEditorNotice(t, err)
			return
		}
	}
	if scope != "" {
		suffix := a.editorSuffix(path)
		if scope == "workspace" {
			if a.plugins.editorDefaults == nil {
				a.plugins.editorDefaults = map[string]string{}
			}
			a.plugins.editorDefaults[suffix] = id
			a.saveSession()
		} else if scope == "user" {
			if a.cfg.Plugins.EditorDefaults == nil {
				a.cfg.Plugins.EditorDefaults = map[string]string{}
			}
			a.cfg.Plugins.EditorDefaults[suffix] = id
			a.persistSettings()
		}
	}
	if t.surface != nil && t.surface.recovery != nil {
		t.editorRecovery = t.surface.recovery
	}
	a.releaseFileEditor(t, "clean")
	if p.ID != "" {
		a.beginFileEditor(t, p, readOnly)
	}
}

// applyPluginEditorDefaults associates each compatible file extension declared
// by pluginID with its editor when no user default exists yet (or always when
// overwrite is true). Returns the number of suffixes updated.
func (a *App) applyPluginEditorDefaults(pluginID string, overwrite bool) int {
	if a.plugins.mgr == nil || pluginID == "" || a.cfg.Plugins.Disabled[pluginID] {
		return 0
	}
	inst, ok := a.plugins.mgr.Instance(pluginID)
	if !ok || len(inst.Manifest.Contributes.Editors) == 0 {
		return 0
	}
	changed := 0
	reg := a.plugins.mgr.Registry()
	for _, ed := range inst.Manifest.Contributes.Editors {
		qid := pluginID + "/" + ed.ID
		for _, ext := range ed.Extensions {
			suffix := strings.ToLower(strings.TrimSpace(ext))
			if suffix == "" {
				continue
			}
			if !overwrite && a.cfg.Plugins.EditorDefaults[suffix] != "" {
				continue
			}
			var matched plugins.Registration[gp.EditorContribution]
			for _, cand := range reg.MatchEditors("sample" + suffix) {
				if cand.QualifiedID() == qid {
					matched = cand
					break
				}
			}
			if matched.ID == "" {
				continue
			}
			if _, _, err := a.plugins.mgr.EditorAccess(matched.ExtensionRef, "sample"+suffix, false); err != nil {
				continue
			}
			if a.cfg.Plugins.EditorDefaults == nil {
				a.cfg.Plugins.EditorDefaults = map[string]string{}
			}
			if a.cfg.Plugins.EditorDefaults[suffix] != qid {
				a.cfg.Plugins.EditorDefaults[suffix] = qid
				changed++
			}
		}
	}
	if changed > 0 {
		a.persistSettings()
	}
	return changed
}

// clearPluginEditorDefaults removes user and workspace default associations
// referencing pluginID, typically after uninstalling the plugin.
func (a *App) clearPluginEditorDefaults(pluginID string) {
	if pluginID == "" {
		return
	}
	prefix := pluginID + "/"
	userChanged := false
	for suffix, qid := range a.cfg.Plugins.EditorDefaults {
		if strings.HasPrefix(qid, prefix) {
			delete(a.cfg.Plugins.EditorDefaults, suffix)
			userChanged = true
		}
	}
	if userChanged {
		a.persistSettings()
	}
	wsChanged := false
	for suffix, qid := range a.plugins.editorDefaults {
		if strings.HasPrefix(qid, prefix) {
			delete(a.plugins.editorDefaults, suffix)
			wsChanged = true
		}
	}
	if wsChanged {
		a.saveSession()
	}
}

func (a *App) pluginEditorDefaultState(pluginID string, ed gp.EditorContribution) (allDefault, anyDefault bool) {
	if pluginID == "" || len(ed.Extensions) == 0 {
		return false, false
	}
	qid := pluginID + "/" + ed.ID
	total := 0
	matched := 0
	for _, ext := range ed.Extensions {
		suffix := strings.ToLower(strings.TrimSpace(ext))
		if suffix == "" {
			continue
		}
		total++
		if a.cfg.Plugins.EditorDefaults[suffix] == qid {
			matched++
		}
	}
	return total > 0 && matched == total, matched > 0
}

func (a *App) setPluginEditorDefault(pluginID string, ed gp.EditorContribution, enable bool) {
	if a.plugins.mgr == nil || pluginID == "" {
		return
	}
	qid := pluginID + "/" + ed.ID
	changed := false
	if enable {
		reg := a.plugins.mgr.Registry()
		for _, ext := range ed.Extensions {
			suffix := strings.ToLower(strings.TrimSpace(ext))
			if suffix == "" {
				continue
			}
			var matched plugins.Registration[gp.EditorContribution]
			for _, cand := range reg.MatchEditors("sample" + suffix) {
				if cand.QualifiedID() == qid {
					matched = cand
					break
				}
			}
			if matched.ID == "" {
				continue
			}
			if _, _, err := a.plugins.mgr.EditorAccess(matched.ExtensionRef, "sample"+suffix, false); err != nil {
				continue
			}
			if a.cfg.Plugins.EditorDefaults == nil {
				a.cfg.Plugins.EditorDefaults = map[string]string{}
			}
			if a.cfg.Plugins.EditorDefaults[suffix] != qid {
				a.cfg.Plugins.EditorDefaults[suffix] = qid
				changed = true
			}
		}
	} else {
		for _, ext := range ed.Extensions {
			suffix := strings.ToLower(strings.TrimSpace(ext))
			if suffix != "" && a.cfg.Plugins.EditorDefaults[suffix] == qid {
				delete(a.cfg.Plugins.EditorDefaults, suffix)
				changed = true
			}
		}
	}
	if changed {
		a.persistSettings()
	}
}

// matchingPluginEditor returns the first enabled, approved, compatible plugin
// editor for absPath, along with its access mode ("edit" or "read") and display name.
func (a *App) matchingPluginEditor(absPath string) (plugins.Registration[gp.EditorContribution], string, string, bool) {
	if a.plugins.mgr == nil || absPath == "" {
		return plugins.Registration[gp.EditorContribution]{}, "", "", false
	}
	for _, cand := range a.plugins.mgr.Registry().MatchEditors(absPath) {
		mode, _, err := a.plugins.mgr.EditorAccess(cand.ExtensionRef, absPath, false)
		if err != nil {
			continue
		}
		name := cand.Value.Title
		if inst, ok := a.plugins.mgr.Instance(cand.PluginID); ok && strings.TrimSpace(inst.Manifest.Name) != "" {
			name = strings.TrimSpace(inst.Manifest.Name)
		}
		if name == "" {
			name = cand.PluginID
		}
		return cand, mode, name, true
	}
	return plugins.Registration[gp.EditorContribution]{}, "", "", false
}

func (a *App) beginFileEditor(t *editorTab, p plugins.Registration[gp.EditorContribution], readOnly bool) {
	mgr, eng, doc := a.plugins.mgr, a.eng, t.doc
	if doc.ExternalReadOnly || doc.VirtualURI != "" || t.modified() || t.surface != nil {
		return
	}
	mode, kind, err := mgr.EditorAccess(p.ExtensionRef, doc.AbsPath, readOnly)
	if err != nil {
		a.fileEditorNotice(t, err)
		a.findEditorRecovery(t)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &fileEditor{plugin: p, ctx: ctx, cancel: cancel, busy: true, readOnly: mode == "read"}
	t.surface = e
	t.editorRecovery = nil
	a.pinFileEditor(t)
	name := filepath.Base(doc.AbsPath)
	writable := mode == "edit"
	go func() {
		f, err := eng.AcquireEditorFile(doc, kind, !writable)
		ro := !writable
		if writable && (errors.Is(err, engine.ErrEditorFileOwned) || errors.Is(err, os.ErrPermission)) {
			f, err = eng.AcquireEditorFile(doc, kind, true)
			ro = true
		}
		var rec *engine.EditorRecovery
		if err == nil {
			if !ro {
				rec, err = f.Recovery()
			} else if !eng.EditorFileOwned(doc.AbsPath) {
				// A read-only fallback must not hide a previous backup,
				// and the backup must not be sent to a read-only plugin.
				rec, err = eng.EditorRecovery(doc)
			}
		}
		var session *plugins.EditorSession
		var tree gp.ViewResult
		if err == nil && rec == nil {
			session, tree, err = openFileEditorSession(ctx, mgr, p.ExtensionRef, name, f.Bytes(), ro)
		}
		// If the window closes before delivery, the UI callback can be
		// dropped. In that case cancellation still releases the lease.
		stop := context.AfterFunc(ctx, func() {
			if f != nil {
				f.Close()
			}
			closeFileSession(session, "error")
		})
		a.postUI(func() {
			if !stop() {
				return
			}
			if t.surface != e || a.eng != eng || a.tabs[doc.AbsPath] != t || a.plugins.mgr != mgr {
				if f != nil {
					f.Close()
				}
				go closeFileSession(session, "error")
				cancel()
				return
			}
			e.file, e.readOnly, e.busy = f, ro, false
			if err != nil || session != nil && !session.Alive() {
				e.session = session
				a.releaseFileEditor(t, "error")
				if err == nil {
					err = errors.New(a.tr("插件已停止，已返回内置编辑器。", "Plugin stopped. Using the built-in editor."))
				}
				a.fileEditorNotice(t, err)
				a.findEditorRecovery(t)
				return
			}
			if rec != nil {
				e.recovery = rec
				return
			}
			e.attach(session, tree, false)
			a.ensureSplitFileEditor(t)
		})
	}()
}

func openFileEditorSession(parent context.Context, mgr *plugins.Manager, ref plugins.ExtensionRef, name string, data []byte, ro bool) (*plugins.EditorSession, gp.ViewResult, error) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	s, err := mgr.OpenEditor(ctx, ref, name, data, ro)
	if err != nil {
		return nil, gp.ViewResult{}, err
	}
	tree, err := s.View(ctx, "main")
	if err != nil {
		closeFileSession(s, "error")
		return nil, gp.ViewResult{}, err
	}
	return s, tree, nil
}

func (e *fileEditor) attach(s *plugins.EditorSession, tree gp.ViewResult, restored bool) {
	e.closeViews()
	e.request = nil
	e.uncertain = false
	e.session, e.state, e.readOnly = s, s.State(), s.ReadOnly()
	e.saved = e.state.StateID
	if restored {
		// The recovered bytes are not the disk baseline. A fresh session
		// may use the same initial ID as its predecessor.
		e.saved = ""
	}
	e.recovery = nil
	e.views = [2]fileEditorView{{id: "main", tree: tree}, {}}
	e.views[0].controls.Sync(tree.Root, e.readOnly)
	e.views[0].controls.Focus("")
	e.problem = ""
	e.refreshFailed = false
}

func (a *App) pinFileEditor(t *editorTab) {
	abs := t.doc.AbsPath
	if a.provisionalAbs == abs {
		a.provisionalAbs = ""
	}
	if !slices.Contains(a.openOrder, abs) {
		a.openOrder = append(a.openOrder, abs)
	}
}

func (a *App) ensureSplitFileEditor(t *editorTab) {
	e := t.surface
	if e == nil || t.doc == nil || e.busy || e.session == nil || e.views[1].id != "" || !a.splitOpen || a.splitAbs != t.doc.AbsPath {
		return
	}
	e.busy = true
	e.splitSerial++
	viewID := fmt.Sprintf("split-%d", e.splitSerial)
	s := e.session
	go func() {
		tree, err := s.View(e.ctx, viewID)
		a.postUI(func() {
			if t.surface != e || e.session != s {
				return
			}
			e.busy = false
			if err != nil || !s.Alive() {
				if err == nil {
					err = errors.New("editor process stopped")
				}
				a.failFileEditorAction(t, err)
				return
			}
			e.views[1] = fileEditorView{id: viewID, tree: tree}
			e.views[1].controls.Sync(tree.Root, e.readOnly)
			a.continueFileEditorAction(t)
		})
	}()
}

func (a *App) detachSplitFileEditor(t *editorTab) bool {
	if t == nil || t.surface == nil {
		return true
	}
	e := t.surface
	if e.busy || e.views[1].controls.Dirty() || e.views[1].pageDraft() {
		a.fileEditorNotice(t, errors.New(a.tr("请先提交右侧的输入，再关闭分栏。", "Commit the input on the right before closing this split.")))
		return false
	}
	id, s := e.views[1].id, e.session
	e.views[1].controls.pager.close()
	e.views[1].controls.closeCanvases()
	e.views[1].controls.closeBitmaps()
	e.views[1].closeWebPage()
	e.views[1] = fileEditorView{}
	if id != "" && s != nil && s.Alive() {
		e.busy = true
		go func() {
			err := s.Detach(e.ctx, id)
			a.postUI(func() {
				if t.surface != e || e.session != s {
					return
				}
				e.busy = false
				if err != nil {
					a.failFileEditorAction(t, err)
					return
				}
				a.continueFileEditorAction(t)
			})
		}()
	}
	return true
}

func closeFileSession(s *plugins.EditorSession, reason string) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Close(ctx, reason)
}

func (a *App) releaseFileEditor(t *editorTab, reason string) {
	if t == nil || t.surface == nil {
		return
	}
	e := t.surface
	t.surface = nil
	e.closeViews()
	e.cancel()
	if e.file != nil {
		e.file.Close()
	}
	if e.session != nil {
		e.session.Retire()
		go closeFileSession(e.session, reason)
	}
}

func (a *App) releaseFileEditors(plugin string) {
	a.releaseSurfacePanels(plugin)
	for _, t := range a.tabs {
		if t != nil && t.surface != nil && (plugin == "" || t.surface.plugin.PluginID == plugin) {
			a.releaseFileEditor(t, "disable")
		}
	}
}

func (a *App) blockFileEditorChange(plugin string) bool {
	for _, t := range a.tabs {
		if t != nil && t.surface != nil && (plugin == "" || t.surface.plugin.PluginID == plugin) && (t.modified() || t.surface.busy) {
			a.fileEditorNotice(t, fmt.Errorf(a.tr("请先处理 %s 中的修改或等待操作完成。", "Resolve changes or wait for the operation in %s first."), t.doc.RelPath))
			return true
		}
	}
	return false
}

// A canceled quit leaves the window alive for the ordinary save prompt.
// Do not infer consent to discard a draft from the existence of a backup.
func (a *App) preventFileEditorExit() bool {
	for _, path := range a.openOrder {
		t := a.tabs[path]
		if t == nil || t.surface == nil {
			continue
		}
		if t.modified() || t.surface.busy && t.surface.session != nil {
			a.activeAbs = path
			a.activeDiffKey, a.plugins.activeTabKey, a.pr.activeTabKey = "", "", ""
			a.page = 0
			a.requestCloseTab(path)
			if a.win != nil {
				restoreAndFocus(a.win)
				a.win.Update(func() {})
			}
			return true
		}
	}
	return false
}
