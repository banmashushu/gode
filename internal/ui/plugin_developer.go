package ui

import (
	"context"
	"errors"
	"time"

	"gode/internal/buildinfo"
	"gode/internal/engine"
	"gode/internal/plugins"
)

type pluginDeveloper struct {
	ctx                                  context.Context
	cancel                               context.CancelFunc
	manager                              *plugins.Manager
	initial, active, pending, queued     *plugins.DevelopmentBuild
	grant                                plugins.DeveloperGrant
	watch, debug, busy, review, watching bool
	status                               string
	generation                           uint64
}

func (a *App) startDeveloper(opts plugins.DevelopmentLaunch) {
	if opts.Build == nil || a.plugins.mgr == nil {
		return
	}
	a.openBottomDock(bottomDeveloper)
	if current := a.plugins.developer; current != nil {
		if current.busy || current.active != nil {
			current.status = a.tr("请先停止当前开发会话。", "Stop the active development session first.")
			return
		}
		current.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &pluginDeveloper{ctx: ctx, cancel: cancel, manager: a.plugins.mgr, initial: opts.Build, watch: opts.Watch, debug: opts.Debug}
	a.plugins.developer = d
	if opts.Approved == opts.Build.Report.Digest {
		d.grant = opts.Build.Approve(opts.Debug)
	}
	a.offerDevelopment(d, opts.Build, false)
}

func (a *App) developerLive(d *pluginDeveloper) bool {
	return a.plugins.developer == d && a.plugins.mgr == d.manager && d.ctx.Err() == nil
}

func (a *App) offerDevelopment(d *pluginDeveloper, b *plugins.DevelopmentBuild, follow bool) {
	if b == nil || !a.developerLive(d) {
		return
	}
	if d.busy {
		d.queued = b
		return
	}
	if b.Report.ID != d.initial.Report.ID {
		d.pending, d.review = nil, false
		d.status = a.tr("插件标识已改变，请停止后重新授权。", "Plugin ID changed. Stop and approve the new plugin.")
		return
	}
	if d.active != nil && b.Report.Digest == d.active.Report.Digest && d.manager.DevelopmentActive(b) {
		d.pending, d.review = nil, false
		d.status = a.tr("构建未变化，继续使用当前进程。", "Build unchanged. Keeping the current process.")
		return
	}
	d.pending = b
	d.review = false
	if !b.Report.Compatible {
		d.status = a.tr("当前宿主缺少所需能力，原实例保留。", "Required capabilities are missing. Previous instance retained.")
		return
	}
	if !d.grant.Allows(b) && (!follow || !d.grant.Follows(b)) {
		d.review = true
		d.status = a.tr("等待本窗口授权，尚未启动候选程序。", "Waiting for window-local approval. The candidate has not started.")
		a.openBottomDock(bottomDeveloper)
		return
	}
	a.applyDevelopment(d, b, b.Approve(d.debug))
}

func (a *App) declineDevelopment(d *pluginDeveloper) {
	if !a.developerLive(d) || d.busy {
		return
	}
	d.pending = nil
	d.review = false
	d.status = a.tr("已取消授权，未替换任何插件。", "Approval cancelled. No changes applied.")
}

func (a *App) inspectDeveloper(dir string, watch bool) {
	mgr := a.plugins.mgr
	if mgr == nil || dir == "" {
		return
	}
	eng := a.eng
	go func() {
		b, err := mgr.InspectDevelopment(context.Background(), dir, buildinfo.Current().Version)
		a.postUI(func() {
			if a.eng != eng || a.plugins.mgr != mgr {
				return
			}
			if err != nil {
				a.plugins.market.InstallErr = err.Error()
				return
			}
			a.settingsOpen = false
			a.startDeveloper(plugins.DevelopmentLaunch{Build: b, Watch: watch})
		})
	}()
}

func (a *App) rescanDeveloper(d *pluginDeveloper) {
	if !a.developerLive(d) || d.busy {
		return
	}
	go func() {
		next, err := d.manager.InspectDevelopment(d.ctx, d.initial.Directory(), buildinfo.Current().Version)
		a.postUI(func() {
			if !a.developerLive(d) {
				return
			}
			if err != nil {
				d.status = a.tr("构建无效，继续使用原实例。", "Invalid build. Previous instance retained.")
				return
			}
			a.offerDevelopment(d, next, d.watch)
		})
	}()
}

// The watcher reads finished artifacts only, off the UI thread. No command
// from the watched directory, build scripts included, is ever invoked here.
func (a *App) watchDeveloper(d *pluginDeveloper) {
	if !d.watch || d.watching || d.active == nil {
		return
	}
	d.watching = true
	initial := d.active
	watchInterval := a.plugins.devWatchInterval
	if watchInterval <= 0 {
		watchInterval = 600 * time.Millisecond
	}
	go func() {
		var stable plugins.StableBuild
		stable.Observe(initial.Report.Digest)
		stable.Observe(initial.Report.Digest)
		failures := 0
		timer := time.NewTimer(watchInterval)
		defer timer.Stop()
		for {
			select {
			case <-d.ctx.Done():
				return
			case <-timer.C:
			}
			b, err := d.manager.InspectDevelopment(d.ctx, initial.Directory(), buildinfo.Current().Version)
			if err != nil {
				stable.Observe("")
				failures++
				if failures == 2 {
					stable = plugins.StableBuild{}
					a.postUI(func() {
						if a.developerLive(d) && !d.busy {
							d.pending, d.review = nil, false
							d.status = a.tr("等待完整的构建产物，原实例仍可用。", "Waiting for a complete build. The active instance is unchanged.")
						}
					})
				}
			} else {
				failures = 0
				if stable.Observe(b.Report.Digest) {
					a.postUI(func() {
						if a.developerLive(d) {
							a.offerDevelopment(d, b, true)
						}
					})
				}
			}
			timer.Reset(watchInterval)
		}
	}()
}

type editorMigration struct {
	tab               *editorTab
	current           *fileEditor
	old               *plugins.EditorSession
	dirty             bool
	file              *engine.EditorFile
	provider, version string
	move              *plugins.RestoredSurface
	panel             *surfacePanel
}

func (a *App) migrationTargets(id string) ([]*editorMigration, error) {
	var all []*editorMigration
	collect := func(t *editorTab, panel *surfacePanel) error {
		if t == nil || t.surface == nil {
			return nil
		}
		e := t.surface
		if panel == nil && e.plugin.PluginID != id || panel != nil && panel.reg.PluginID != id {
			return nil
		}
		if e.busy || e.request != nil || e.recovery != nil || e.uncertain || e.conflict || e.refreshFailed || !e.session.Alive() {
			return plugins.ErrReloadBusy
		}
		for i := range e.views {
			v := &e.views[i]
			if v.controls.Dirty() || v.controls.pending != nil || v.controls.action != nil || v.controls.composition != nil || v.pageDraft() {
				return plugins.ErrReloadBusy
			}
		}
		all = append(all, &editorMigration{tab: t, current: e, old: e.session, dirty: e.state.StateID != e.saved, file: e.file, provider: e.plugin.QualifiedID(), version: e.plugin.Version, panel: panel})
		return nil
	}
	for _, t := range a.tabs {
		if err := collect(t, nil); err != nil {
			return nil, err
		}
	}
	for _, p := range a.plugins.panels {
		if err := collect(&p.tab, p); err != nil {
			return nil, err
		}
	}
	return all, nil
}

func (r *editorMigration) source() (plugins.MigrationSource, error) {
	if r.file == nil {
		return plugins.MigrationSource{}, nil
	}
	if err := r.file.Check(); err != nil {
		return plugins.MigrationSource{}, err
	}
	if !r.dirty {
		return plugins.MigrationSource{Data: r.file.Bytes()}, nil
	}
	rec, err := r.file.Recovery()
	if err != nil || rec == nil || rec.Conflict || rec.Provider != r.provider || rec.Version != r.version {
		return plugins.MigrationSource{}, plugins.ErrDevelopmentRestore
	}
	return plugins.MigrationSource{Dirty: true, Data: rec.Data}, nil
}

func (a *App) applyDevelopment(d *pluginDeveloper, b *plugins.DevelopmentBuild, grant plugins.DeveloperGrant) {
	if !a.developerLive(d) || d.busy || !grant.Allows(b) {
		return
	}
	d.review = false
	_, err := a.migrationTargets(b.Report.ID)
	if err != nil {
		d.status = a.tr("有未提交输入、待处理操作或文件冲突。处理后点击重试。", "Finish input or resolve pending changes, then retry.")
		return
	}
	d.busy = true
	d.status = a.tr("正在验证候选进程与文档快照…", "Checking candidate and document snapshots…")
	// Keep the previous version interactive while staging and handshaking.
	// Only the second inspection, on the UI thread, owns migration inputs.
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
		tx, err := d.manager.PrepareDevelopment(ctx, b, grant)
		cancel()
		stop := context.AfterFunc(d.ctx, func() {
			if tx != nil {
				tx.Abort()
			}
		})
		a.postUI(func() {
			if !stop() || !a.developerLive(d) {
				if tx != nil {
					go tx.Abort()
				}
				return
			}
			if err != nil {
				d.busy = false
				d.status = a.tr("构建校验或握手失败。候选已丢弃，原实例保持不变。", "Validation or handshake failed. Previous build retained.")
				a.flushDeveloperQueue(d)
				return
			}
			targets, err := a.migrationTargets(b.Report.ID)
			if err != nil {
				d.status = a.tr("检测到新输入，切换已暂停。请处理后重试。", "New input detected. Finish editing before retrying.")
				go func() {
					tx.Abort()
					a.postUI(func() {
						if a.developerLive(d) {
							d.busy = false
							a.flushDeveloperQueue(d)
						}
					})
				}()
				return
			}
			a.restoreDevelopment(d, b, grant, tx, targets)
		})
	}()
}

func (a *App) flushDeveloperQueue(d *pluginDeveloper) {
	if queued := d.queued; queued != nil {
		d.queued = nil
		a.offerDevelopment(d, queued, d.watch)
	}
}

func (a *App) restoreDevelopment(d *pluginDeveloper, b *plugins.DevelopmentBuild, grant plugins.DeveloperGrant, tx *plugins.DevelopmentChange, targets []*editorMigration) {
	var pages []<-chan bool
	for _, r := range targets {
		r.current.busy, r.current.reloading = true, true
		for i := range r.current.views {
			view := &r.current.views[i]
			view.controls.pager.suspend()
			if view.memory != nil {
				pages = append(pages, view.memory.BeginReload())
			}
		}
	}
	settleDelay := a.plugins.devSettleDelay
	if settleDelay <= 0 {
		settleDelay = 450 * time.Millisecond
	}
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, 45*time.Second)
		defer cancel()
		err := awaitPageInputs(ctx, pages)
		if err == nil {
			for _, r := range targets {
				var src plugins.MigrationSource
				src, err = r.source()
				if err == nil {
					r.move, err = tx.Restore(ctx, r.old, src)
				}
				if err != nil {
					break
				}
			}
		}
		if err == nil {
			err = tx.Seal()
		}
		if err == nil && !tx.PagesOnly() {
			// Keep the previous process parked while detecting immediate exits.
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(settleDelay):
			}
		}
		if err == nil {
			err = tx.Probe(ctx)
		}
		if err == nil {
			for _, r := range targets {
				if r.file != nil {
					if err = r.file.Check(); err != nil {
						break
					}
				}
			}
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			tx.Abort()
		}
		// If the window closes before postUI runs, a pending process and the
		// old writer must still be released. A canceled delivery cannot commit.
		stop := context.AfterFunc(d.ctx, tx.Abort)
		a.postUI(func() {
			if !stop() || !a.developerLive(d) {
				go tx.Abort()
				return
			}
			if err == nil {
				for _, r := range targets {
					if r.tab.surface != r.current || r.current.session != r.old || !r.current.reloading || r.current.views[0].pageDraft() || r.current.views[1].pageDraft() {
						err = plugins.ErrDevelopmentRestore
						break
					}
				}
			}
			if err == nil {
				err = tx.Finish()
			}
			if err != nil {
				tx.AbortAsync()
			}
			for _, r := range targets {
				if r.tab.surface != r.current {
					continue
				}
				if err == nil {
					a.applyMigratedSurface(r, tx.PagesOnly())
				}
				r.current.busy, r.current.reloading = false, false
				if r.tab.doc != nil {
					a.continueFileEditorAction(r.tab)
				}
			}
			d.busy = false
			if err != nil {
				d.status = a.tr("切换失败，候选已丢弃，保留原实例。", "Reload failed. Candidate discarded. Previous instance retained.")
				if errors.Is(err, plugins.ErrDevelopmentCompatibility) {
					d.status = a.tr("新版本与已打开的文档或面板不兼容，原实例已保留。请保存并关闭相关标签后重试。", "The candidate is incompatible with an open document or panel. Previous instance retained. Save and close the affected tabs before retrying.")
				} else if errors.Is(err, plugins.ErrDevelopmentRestore) {
					d.status = a.tr("未能验证所有会话。请先保存或另存，再重试。", "Could not validate all sessions. Save or export a copy and retry.")
				} else if errors.Is(err, plugins.ErrReloadBusy) {
					d.status = a.tr("页面仍在编辑或未响应，已保留原实例。完成输入后请重试。", "A page is editing or did not respond. Finish input and retry. Previous instance retained.")
				}
			} else {
				d.active, d.pending, d.grant = b, nil, grant
				d.generation++
				d.status = a.tr("开发版已在本窗口启用。", "Development build active in this window.")
				if tx.PagesOnly() {
					d.status = a.tr("页面资源已刷新，插件进程和撤销历史已保留。", "Pages refreshed. Process and undo history retained.")
				} else if len(targets) > 0 {
					d.status = a.tr("已恢复文档与分栏。新进程的撤销历史已重置。", "Documents and splits restored. Undo history reset for the new process.")
					a.notifyToastSilentLog(b.Report.ID, d.status, "info")
				}
				a.navigation.catalog = nil
				a.watchDeveloper(d)
			}
			a.flushDeveloperQueue(d)
		})
	}()
}

func awaitPageInputs(ctx context.Context, pages []<-chan bool) error {
	if len(pages) == 0 {
		return ctx.Err()
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, pending := range pages {
		select {
		case clean := <-pending:
			if !clean {
				return plugins.ErrReloadBusy
			}
		case <-check.Done():
			return plugins.ErrReloadBusy
		}
	}
	return ctx.Err()
}

// Keep the host's existing file lease, controls, selection and scroll state.
// Only the RPC endpoint, verified tree, version and page lifetime change.
func (a *App) applyMigratedSurface(r *editorMigration, pagesOnly bool) {
	e := r.current
	if !pagesOnly {
		e.session = r.move.Session
		e.state = e.session.State()
		e.saved = e.state.StateID
		if r.dirty {
			e.saved = ""
		}
		reg := a.plugins.mgr.Registry()
		ref := e.session.Ref()
		if r.panel == nil {
			e.plugin, _ = reg.Editors.Lookup(ref.PluginID, ref.ID)
		} else {
			r.panel.reg, _ = reg.Panels.Lookup(ref.PluginID, ref.ID)
		}
	}
	for i := range e.views {
		v := &e.views[i]
		if v.id == "" {
			continue
		}
		if e.session.Renderer() == "webview" {
			v.closeWebPage()
		}
		if pagesOnly {
			continue
		}
		v.controls.pager.close()
		v.controls.pager = nil
		v.controls.resetCanvasBindings()
		v.controls.resetBitmapBindings()
		v.updateTree(r.move.Views[v.id], e.readOnly)
	}
	e.problem = ""
}

func (a *App) stopDeveloper(d *pluginDeveloper) {
	if !a.developerLive(d) || d.busy {
		return
	}
	if d.active != nil && a.blockFileEditorChange(d.active.Report.ID) {
		return
	}
	if d.active != nil {
		d.busy = true
		id := d.active.Report.ID
		d.status = a.tr("正在停止开发会话…", "Stopping development session…")
		a.releaseFileEditors(id)
		go func() {
			err := d.manager.EndDevelopment(id)
			a.postUI(func() {
				if !a.developerLive(d) {
					return
				}
				if err != nil {
					d.busy = false
					d.status = a.tr("有会话仍在使用此插件，请稍后重试。", "A session is still in use. Try again after closing it.")
					return
				}
				a.cancelDevelopment()
				a.navigation.catalog = nil
			})
		}()
		return
	}
	a.cancelDevelopment()
}

func (a *App) cancelDevelopment() {
	if d := a.plugins.developer; d != nil {
		d.cancel()
		a.plugins.developer = nil
		if a.bottomTab == bottomDeveloper {
			a.bottomTab = bottomProblems
			a.showBottom = false
		}
	}
}
