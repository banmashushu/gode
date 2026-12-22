package plugins

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	gp "gode/pkg/godeplugin"
)

var (
	ErrReloadBusy               = errors.New("plugin reload in progress")
	ErrDevelopmentTrust         = errors.New("explicit approval required for this development build")
	ErrDevelopmentCompatibility = errors.New("incompatible development provider or renderer")
	ErrDevelopmentRestore       = errors.New("could not verify all development snapshots")
)

type developmentRuntime struct {
	base      *developmentSnapshot
	current   atomic.Pointer[developmentSnapshot]
	debug     bool
	home      string
	closeOnce sync.Once
}

func developmentEnvironment(parent []string, home string, debug bool) []string {
	var env []string
	for _, v := range extensionEnvironment(parent) {
		name, _, _ := strings.Cut(v, "=")
		switch strings.ToUpper(name) {
		case "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "SYSTEMROOT", "WINDIR", "PATHEXT", "COMSPEC":
			env = append(env, v)
		}
	}
	for _, key := range []string{"HOME", "USERPROFILE", "TMPDIR", "TMP", "TEMP", "LOCALAPPDATA", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		env = append(env, key+"="+home)
	}
	env = append(env, "GODE_DEV_SESSION=1")
	if debug {
		env = append(env, "GODE_DEBUG_ATTACH=1")
	}
	return env
}

func (p *catalogPlugin) stopRuntime() {
	if p == nil {
		return
	}
	if p.instance != nil {
		_ = p.instance.Stop()
	}
	if d := p.development; d != nil {
		d.closeOnce.Do(func() {
			d.current.Load().close()
			d.base.close()
			if d.home != "" {
				_ = os.RemoveAll(d.home)
			}
		})
	}
}
func (m *Manager) preparing(p *catalogPlugin) bool {
	if p == nil || p.development == nil || m.closed.Load() {
		return false
	}
	m.mu.RLock()
	staging := m.pendingDev != nil && m.pendingDev.candidate == p
	m.mu.RUnlock()
	return staging && m.isEnabled(p.manifest.ID) && p.workspace == m.primaryWorkspace()
}

// DevelopmentActive recognizes a no-op rescan without destroying an
// existing process, document session, undo history or page generation.
func (m *Manager) DevelopmentActive(b *DevelopmentBuild) bool {
	if b == nil {
		return false
	}
	p := m.snapshot().plugins[b.manifest.ID]
	if p == nil || p.development == nil || !m.current(p) {
		return false
	}
	last := p.development.current.Load().build
	state, _ := p.instance.State()
	return last.Directory() == b.Directory() && last.Report.Digest == b.Report.Digest &&
		(state == StateRunning || p.manifest.Runtime.Kind == "declarative")
}

func (m *Manager) developmentBusy(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.pendingDev != nil && m.pendingDev.id == id || m.development[id] != nil {
		return true
	}
	for s := range m.editorSessions {
		if s.ref.PluginID == id {
			return true
		}
	}
	return false
}

// A change is owned by one window and affects exactly one plugin. Neither
// the public registry nor v1 actions can reach the candidate before Finish.
// During probation both generations' document writers stay frozen.
type DevelopmentChange struct {
	mu                   sync.Mutex
	manager              *Manager
	id                   string
	old, candidate       *catalogPlugin
	registry             *ExtensionRegistry
	cmd                  *exec.Cmd
	staged               *developmentSnapshot
	pagesOnly            bool
	sealed, probed, done bool
	release              func()
	moves                map[*EditorSession]*RestoredSurface
}

func (tx *DevelopmentChange) PagesOnly() bool { return tx.pagesOnly }
func (m *Manager) PrepareDevelopment(ctx context.Context, b *DevelopmentBuild, grant DeveloperGrant) (*DevelopmentChange, error) {
	if b == nil || !grant.Allows(b) {
		return nil, ErrDevelopmentTrust
	}
	if !b.Report.Compatible || b.manifest.CapabilityProfile().Compatibility(m.hostCapabilities) == "unsupported" {
		return nil, ErrDevelopmentCompatibility
	}
	snap, err := b.stage(ctx)
	if err != nil {
		return nil, err
	}
	tx := &DevelopmentChange{manager: m, id: b.manifest.ID, staged: snap, moves: make(map[*EditorSession]*RestoredSurface)}
	tx.release, err = reserveEditorPackage(m.UserPluginsDir(), tx.id, false)
	if err != nil {
		snap.close()
		return nil, err
	}
	tx.mu.Lock()
	err = tx.reserve(grant)
	if err == nil && !tx.pagesOnly {
		err = tx.start(ctx)
	}
	tx.mu.Unlock()
	if err != nil {
		tx.Abort()
		return nil, err
	}
	return tx, nil
}

func (tx *DevelopmentChange) reserve(grant DeveloperGrant) error {
	m := tx.manager
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if !m.isEnabled(tx.id) {
		return errors.New("plugin is disabled")
	}
	scope := m.primaryWorkspace()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed.Load() || m.pendingDev != nil {
		return ErrReloadBusy
	}
	tx.old = m.registry.plugins[tx.id]
	if tx.old != nil && tx.old.development != nil {
		dev := tx.old.development
		state, _ := tx.old.instance.State()
		if dev.debug == grant.Debug && tx.staged.build.PagesOnly(dev.current.Load().build) && state == StateRunning {
			tx.pagesOnly = true
			tx.candidate = tx.old
			tx.registry = m.registry
			tx.old.instance.mu.Lock()
			tx.cmd = tx.old.instance.cmd
			tx.old.instance.mu.Unlock()
		}
	}
	if !tx.pagesOnly {
		mf := cloneManifest(tx.staged.build.manifest)
		d := &developmentRuntime{base: tx.staged, debug: grant.Debug}
		d.current.Store(tx.staged)
		p := &catalogPlugin{manifest: mf, dir: tx.staged.dir, source: SourceDev, permissions: slices.Clone(mf.Permissions), trusted: true, generation: nextInstanceGeneration.Add(1), workspace: scope, webDigest: tx.staged.build.web, development: d}
		tx.candidate = p
		owners := maps.Clone(m.registry.plugins)
		if owners == nil {
			owners = map[string]*catalogPlugin{}
		}
		owners[tx.id] = p
		tx.registry = newRegistry(m.registry.Version+1, owners, m.registry.Diagnostics(), m.isEnabled)
	}
	m.pendingDev = tx
	return nil
}

func (tx *DevelopmentChange) start(ctx context.Context) error {
	m, p := tx.manager, tx.candidate
	dir, err := os.MkdirTemp("", "gode-dev-home-*")
	if err != nil {
		return errors.New("cannot create isolated plugin home")
	}
	p.development.home = dir
	m.bindInstance(p)
	if err = p.instance.EnsureStarted(ctx); err != nil {
		return errors.New("candidate handshake " + outcome(err))
	}
	if p.manifest.Runtime.Kind == "declarative" {
		return nil
	}
	p.instance.mu.Lock()
	tx.cmd = p.instance.cmd
	p.instance.mu.Unlock()
	if tx.cmd == nil {
		return errInstanceRetired
	}
	check := func(ref ExtensionRef) bool {
		// A missing platform feature must not disable unrelated editors.
		// Require the runtime to honor every statically supported entry.
		pref := m.rendererPreferenceFor(ref)
		if _, err := tx.registry.selectProviderWithPreference(ref, false, m.hostCapabilities, pref); err != nil {
			return true
		}
		_, err := tx.registry.selectProviderWithPreference(ref, false, p.instance.providerCapabilities(ref), pref)
		return err == nil
	}
	for _, editor := range tx.registry.Editors.Entries() {
		if editor.PluginID == tx.id && !check(editor.ExtensionRef) {
			return ErrDevelopmentCompatibility
		}
	}
	for _, panel := range tx.registry.Panels.Entries() {
		if panel.PluginID == tx.id && !check(panel.ExtensionRef) {
			return ErrDevelopmentCompatibility
		}
	}
	return ctx.Err()
}

func (tx *DevelopmentChange) live() bool {
	p := tx.candidate
	if p == nil || !tx.manager.preparing(p) {
		return false
	}
	if p.manifest.Runtime.Kind == "declarative" {
		return true
	}
	inst := p.instance
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return tx.cmd != nil && inst.activeLocked(tx.cmd) && inst.state == StateRunning
}

// Seal verifies the complete session set before probation. It keeps the
// current registry intact, including any unrelated installs or removals.
func (tx *DevelopmentChange) Seal() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done || tx.sealed || !tx.live() {
		return errInstanceRetired
	}
	m := tx.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed.Load() || m.pendingDev != tx || m.registry.plugins[tx.id] != tx.old {
		return errInstanceRetired
	}
	// A view opened, closed or changed while the candidate was preparing.
	// Nothing is transferred unless the exact set can be restored.
	for s := range m.editorSessions {
		if s.owner == tx.old && tx.moves[s] == nil {
			return ErrDevelopmentRestore
		}
	}
	for old, replacement := range tx.moves {
		if _, ok := m.editorSessions[old]; !ok || old.stopped.Load() || replacement.Session.stopped.Load() || !old.frozen.Load() {
			return ErrDevelopmentRestore
		}
	}
	tx.sealed = true
	return nil
}

// Probe is intentionally separate from Seal. The UI keeps the previous
// controls mounted and read-only during probation and may still roll back.
func (tx *DevelopmentChange) Probe(ctx context.Context) error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done || !tx.sealed || !tx.live() {
		return errInstanceRetired
	}
	for _, move := range tx.moves {
		s := move.Session
		var status gp.StatusResult
		if err := s.call(ctx, gp.MethodSurfaceStatus, gp.StatusRequest{SessionID: s.id}, &status); err != nil || status.State != s.State() {
			return ErrDevelopmentRestore
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	tx.probed = true
	return nil
}

// Finish and Abort release locks before stopping a subprocess. Retire is
// synchronous, so obsolete requests cannot acquire fresh document authority.
func (tx *DevelopmentChange) Finish() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done || !tx.sealed || !tx.probed || !tx.live() {
		return errInstanceRetired
	}
	m := tx.manager
	m.mu.Lock()
	if m.pendingDev != tx || m.closed.Load() || m.registry.plugins[tx.id] != tx.old {
		m.mu.Unlock()
		return errInstanceRetired
	}
	for old, v := range tx.moves {
		if _, ok := m.editorSessions[old]; !ok || old.stopped.Load() || v.Session.stopped.Load() || !old.frozen.Load() {
			m.mu.Unlock()
			return ErrDevelopmentRestore
		}
	}
	var discard *developmentSnapshot
	if tx.pagesOnly {
		d := tx.old.development
		previous := d.current.Swap(tx.staged)
		if previous != d.base {
			discard = previous
		}
		for s, v := range tx.moves {
			if v.page != nil {
				s.pageOverride.Store(v.page)
			}
		}
	} else {
		for old, v := range tx.moves {
			delete(m.editorSessions, old)
			m.editorSessions[v.Session] = struct{}{}
		}
		// A different extension may have been detached during preflight.
		// Merge only this owner into the latest registry, not its old snapshot.
		owners := maps.Clone(m.registry.plugins)
		if owners == nil {
			owners = map[string]*catalogPlugin{}
		}
		owners[tx.id] = tx.candidate
		m.publishLocked(newRegistry(m.registry.Version+1, owners, m.registry.Diagnostics(), m.isEnabled))
		if m.development == nil {
			m.development = map[string]*catalogPlugin{}
		}
		m.development[tx.id] = tx.candidate
		if tx.old != nil {
			tx.old.instance.retire()
		}
	}
	m.pendingDev = nil
	reload := m.deferReload
	m.deferReload = false
	tx.done = true
	m.mu.Unlock()
	for old, v := range tx.moves {
		if !tx.pagesOnly {
			old.Retire()
			for id := range v.Views {
				v.Session.owner.hints.attach(v.Session, id)
			}
		}
		v.Session.frozen.Store(false)
	}
	tx.release()
	if discard != nil {
		go discard.close()
	}
	if !tx.pagesOnly && tx.old != nil {
		go tx.old.stopRuntime()
	}
	if reload {
		go m.Reload()
	}
	if m.onChange != nil {
		m.onChange()
	}
	return nil
}

func (tx *DevelopmentChange) Abort() { tx.abort(false) }

// AbortAsync restores the previous writer before returning but never waits
// for the rejected subprocess or its temporary directories on the UI thread.
func (tx *DevelopmentChange) AbortAsync() { tx.abort(true) }

func (tx *DevelopmentChange) abort(async bool) {
	if tx == nil {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done {
		return
	}
	tx.done = true
	m := tx.manager
	m.mu.Lock()
	reload := false
	if m.pendingDev == tx {
		m.pendingDev = nil
		reload = m.deferReload
		m.deferReload = false
	}
	m.mu.Unlock()
	for old, v := range tx.moves {
		old.frozen.Store(false)
		if v != nil && v.Session != nil && v.Session != old {
			v.Session.Retire()
		}
	}
	cleanup := tx.staged.close
	if tx.candidate != nil && !tx.pagesOnly {
		if tx.candidate.instance != nil {
			tx.candidate.instance.retire()
		}
		cleanup = tx.candidate.stopRuntime
	}
	if async {
		go cleanup()
	} else {
		cleanup()
	}
	tx.release()
	if reload {
		go m.Reload()
	}
}

func (m *Manager) EndDevelopment(id string) error {
	m.reloadMu.Lock()
	// Remove the overlay before scanning the installed version. A scan
	// already in progress must not resurrect the retired process.
	p, err := m.removeDevelopment(id)
	m.reloadMu.Unlock()
	if err != nil || p == nil {
		return err
	}
	p.stopRuntime()
	m.Reload()
	return nil
}

func (m *Manager) removeDevelopment(id string) (*catalogPlugin, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.development[id]
	if p == nil {
		return nil, nil
	}
	if m.pendingDev != nil {
		return nil, ErrReloadBusy
	}
	for s := range m.editorSessions {
		if s.owner == p {
			return nil, ErrEditorInUse
		}
	}
	p.instance.retire()
	delete(m.development, id)
	owners := maps.Clone(m.registry.plugins)
	delete(owners, id)
	m.publishLocked(newRegistry(m.registry.Version+1, owners, m.registry.Diagnostics(), m.isEnabled))
	return p, nil
}

// Resolve development snapshots for static page-only changes. Never serve
// from the mutable source directory, even when only CSS was changed.
func (p *catalogPlugin) pageSource() (string, string) {
	if d := p.development; d != nil {
		snap := d.current.Load()
		return snap.dir, snap.build.web
	}
	return p.dir, p.webDigest
}
