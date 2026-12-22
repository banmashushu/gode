package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	gp "gode/pkg/godeplugin"
)

// NativeEditorCapabilities is the complete set implemented by the file tab.
// Offering a renderer is a promise to handle all its required controls.
func NativeEditorCapabilities() []string {
	return []string{gp.CapabilitySurface, gp.CapabilityEditor, gp.CapabilityNative, gp.CapabilityGrid, gp.CapabilityWidgets, gp.CapabilityCanvas, gp.CapabilityBitmap, gp.CapabilityBitmapSHM}
}

// EditorSession is scoped to a single physical document and a single plugin
// process. Each split has its own view, while all mutations share one queue.
// The host owns every write destination. No path is accepted from the plugin.
type EditorSession struct {
	frozen                 atomic.Bool
	pageOverride           atomic.Pointer[WebResources]
	sourceName, sourceKind string
	viewCount              atomic.Int32
	revision               atomic.Uint64
	workspace              workspaceAccess
	batch                  *effectBatch
	manager                *Manager
	ref                    ExtensionRef
	documentID             string
	panel                  bool
	web                    *WebResources
	caps                   []string
	renderCaps             []string
	availableRenderers     []string
	owner                  *catalogPlugin
	cmd                    *exec.Cmd
	id                     string
	readOnly               bool
	stopped                atomic.Bool
	releasePackage         func()
	grid                   bool
	pageContext            context.Context
	stopPages              context.CancelFunc

	mu              sync.Mutex
	readers         map[*editorPageRead]struct{}
	state           gp.State
	views           map[string]gp.ViewResult
	canvasVersions  map[string]map[string]uint64
	bitmapSeqs      map[string]map[string]uint64
	shmBuffers      map[shmBufferKey]*hostSHMBuffer
	attachingSHM    map[shmBufferKey]bool
	pendingSHMBytes int64
	pendingSHMCount int
	closed          bool
}

// EditorAccess rechecks the suffix and grants without launching the plugin.
// Callers can thus acquire a read-only file lease even for an edit provider.
func (m *Manager) EditorAccess(ref ExtensionRef, name string, readOnly bool) (mode, kind string, err error) {
	r := m.snapshot()
	e, err := r.ResolveEditor(name, EditorSelection{Explicit: ref.QualifiedID()})
	if err != nil || e.ExtensionRef != ref || ref.Point != "editors" {
		return "", "", fmt.Errorf("no matching editor %q for this file", ref.QualifiedID())
	}
	p := r.plugins[ref.PluginID]
	if p == nil || !p.trusted || !m.current(p) {
		return "", "", fmt.Errorf("editor %q is disabled or not approved", ref.QualifiedID())
	}
	choice, err := r.selectProviderWithPreference(ref, readOnly, m.hostCapabilities, m.rendererPreferenceFor(ref))
	if err != nil {
		return "", "", err
	}
	return choice.Mode, e.Value.Source, nil
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (m *Manager) OpenEditor(ctx context.Context, ref ExtensionRef, name string, data []byte, readOnly bool) (*EditorSession, error) {
	name = name[strings.LastIndexAny(name, "/\\")+1:]
	mode, kind, err := m.EditorAccess(ref, name, readOnly)
	if err != nil {
		return nil, err
	}
	if len(data) > gp.MaxDocumentBytes || !gp.ValidSurfaceID(name) || kind == "text" && !utf8.Valid(data) {
		return nil, errors.New("invalid filename, text encoding or oversized document")
	}
	src := &gp.Source{DocumentID: randomHex(16), Name: name, Kind: kind, Size: int64(len(data)), SHA256: digest(data)}
	return m.openSurface(ctx, ref, mode, src, data)
}

// OpenPanel binds a fileless model to a manager and process generation.
// No active document, buffer, file name or file authority is inherited.
func (m *Manager) OpenPanel(ctx context.Context, ref ExtensionRef) (*EditorSession, error) {
	if ref.Point != "panels" {
		return nil, errors.New("not a panel registration")
	}
	return m.openSurface(ctx, ref, "panel", nil, nil)
}

func (m *Manager) openSurface(ctx context.Context, ref ExtensionRef, mode string, source *gp.Source, data []byte) (*EditorSession, error) {
	readOnly := mode == "read"
	activation, err := m.ActivateProvider(ctx, ref, readOnly)
	if err != nil {
		return nil, err
	}
	if activation.Mode != mode {
		return nil, errInstanceRetired
	}
	return m.openBound(ctx, m.snapshot(), ref, mode, source, data, false)
}

// openBound is also used for a private candidate. It is inaccessible via
// the public registry and never holds a file lease during preflight.
func (m *Manager) openBound(ctx context.Context, r *ExtensionRegistry, ref ExtensionRef, mode string, source *gp.Source, data []byte, staging bool) (*EditorSession, error) {
	readOnly := mode == "read"
	p := r.plugins[ref.PluginID]
	if p == nil || p.generation != ref.Generation {
		return nil, errInstanceRetired
	}
	base := m.UserPluginsDir()
	if p.development != nil {
		base = p.dir
	}
	release, err := reserveEditorPackage(base, ref.PluginID, false)
	if err != nil {
		return nil, err
	}
	unpin, err := m.pinInstallation(p)
	if err != nil {
		release()
		return nil, err
	}
	local := release
	release = func() { unpin(); local() }
	defer func() {
		if release != nil {
			release()
		}
	}()
	pref := m.rendererPreferenceFor(ref)
	inst := p.instance
	inst.mu.Lock()
	cmd := inst.cmd
	// Recheck the negotiated capabilities under the same lock as cmd. A
	// restart between activation and binding cannot inherit a previous grant.
	caps := inst.providerCapabilitiesLocked(ref)
	_, compat, compatErr := r.compatibleRenderers(ref, readOnly, caps)
	choice, err := r.selectProviderWithPreference(ref, readOnly, caps, pref)
	active := cmd != nil && inst.activeLocked(cmd) && inst.state == StateRunning
	inst.mu.Unlock()
	if err != nil || compatErr != nil || !active || choice.Mode != mode {
		return nil, errInstanceRetired
	}
	s := &EditorSession{manager: m, owner: p, cmd: cmd, id: randomHex(16), readOnly: readOnly, views: map[string]gp.ViewResult{}, panel: mode == "panel", ref: ref, caps: caps, availableRenderers: rendererKinds(compat)}
	if source != nil {
		s.documentID = source.DocumentID
		s.sourceKind, s.sourceName = source.Kind, source.Name
	}
	s.bindWorkspace()
	if choice.Renderer.Kind == "webview" {
		s.web, err = p.pageResources(choice.Renderer)
		if err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	if m.closed.Load() || !staging && (m.registry.plugins[ref.PluginID] != p || m.pendingDev != nil && m.pendingDev.id == ref.PluginID) || staging && (m.pendingDev == nil || m.pendingDev.candidate != p) {
		m.mu.Unlock()
		return nil, errInstanceRetired
	}
	if m.editorSessions == nil {
		m.editorSessions = make(map[*EditorSession]struct{})
	}
	// selectProvider already checked the declaration against both peers.
	// A mixed package must not lend grid/widgets/canvas/bitmap access to an unrelated form.
	if s.web == nil {
		s.renderCaps = computeSessionRenderCaps(caps, choice.Renderer.Requires)
	}
	s.grid = slices.Contains(s.renderCaps, gp.CapabilityGrid)
	if s.grid || slices.Contains(s.renderCaps, gp.CapabilityCanvas) || slices.Contains(s.renderCaps, gp.CapabilityBitmap) {
		s.pageContext, s.stopPages = context.WithCancel(context.Background())
	}
	s.releasePackage = release
	if staging {
		s.frozen.Store(true)
	} else {
		m.editorSessions[s] = struct{}{}
	}
	m.mu.Unlock()
	release = nil
	if data == nil {
		data = []byte{}
	}
	req := gp.OpenRequest{SessionID: s.id, ProviderID: ref.ID, Mode: mode, Renderer: s.Renderer(), Source: source}
	if len(s.renderCaps) > 0 && slices.Contains(caps, gp.CapabilityProviders) {
		list := gp.CapabilityList(slices.Clone(s.renderCaps))
		req.RenderCapabilities = &list
	}
	if err = s.load(ctx, req, data); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
		defer cancel()
		_ = s.Close(cleanup, "error")
		return nil, err
	}
	return s, nil
}

func (s *EditorSession) load(ctx context.Context, req gp.OpenRequest, data []byte) error {
	var opened gp.OpenResult
	if err := s.call(ctx, gp.MethodSurfaceOpen, req, &opened); err != nil {
		return err
	}
	if s.panel {
		if opened.Status != "ready" || opened.State == nil || opened.Revision != 0 || opened.CanUndo || opened.CanRedo || !validEditorState(*opened.State) {
			return errors.New("invalid panel state")
		}
		s.state = *opened.State
		return nil
	}
	if opened.Status != "loading" {
		return errors.New("editor did not enter loading state")
	}
	for start := 0; ; {
		end := min(start+gp.MaxChunkBytes, len(data))
		chunk := gp.LoadRequest{SessionID: s.id, Offset: int64(start), Data: data[start:end], Last: end == len(data)}
		var res gp.LoadResult
		if err := s.call(ctx, gp.MethodSurfaceLoad, chunk, &res); err != nil {
			return err
		}
		if res.NextOffset != int64(end) || !chunk.Last && res.Status != "loading" {
			return errors.New("invalid editor snapshot acknowledgement")
		}
		if chunk.Last {
			if res.Status != "ready" || res.Revision != 0 || !validEditorState(res.State) {
				return errors.New("invalid initial editor state")
			}
			s.state = res.State
			return nil
		}
		start = end
	}
}

func computeSessionRenderCaps(providerCaps, rendererRequires []string) []string {
	out := make([]string, 0, 6)
	if slices.Contains(providerCaps, gp.CapabilityNative) {
		out = append(out, gp.CapabilityNative)
	}
	for _, capName := range []string{gp.CapabilityGrid, gp.CapabilityWidgets, gp.CapabilityCanvas, gp.CapabilityBitmap} {
		if slices.Contains(providerCaps, capName) && slices.Contains(rendererRequires, capName) {
			out = append(out, capName)
		}
	}
	// ui.bitmap.shm/1 is an optional transport acceleration for ui.bitmap/1:
	// enable it whenever the provider negotiated ui.bitmap.shm/1 and the
	// renderer declares ui.bitmap/1 (or ui.bitmap.shm/1).
	if slices.Contains(out, gp.CapabilityBitmap) && slices.Contains(providerCaps, gp.CapabilityBitmapSHM) &&
		(slices.Contains(rendererRequires, gp.CapabilityBitmap) || slices.Contains(rendererRequires, gp.CapabilityBitmapSHM)) {
		out = append(out, gp.CapabilityBitmapSHM)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *EditorSession) RenderCapabilities() []string {
	return slices.Clone(s.renderCaps)
}

func validEditorState(st gp.State) bool {
	return st.Revision <= 1<<53-1 && gp.ValidSurfaceID(st.StateID)
}

// At revision zero and on empty files, Go zero values can otherwise turn
// omitted acknowledgements into successful replies. The save path decodes
// its own mandatory numeric fields and strict Base64 in editor_save.go.
func validateEditorReply(method string, raw json.RawMessage) error {
	switch method {
	case gp.MethodSurfaceQuery:
		if len(raw) > gp.MaxGridPageBytes {
			return &gp.RPCError{Code: gp.CodeLimit, Message: "Grid page exceeds 2 MiB"}
		}
		if len(raw) == 0 || string(raw) == "null" {
			return errors.New("empty grid reply")
		}
		return nil
	case gp.MethodSurfaceCanvas:
		if len(raw) > gp.MaxCanvasBytes {
			return &gp.RPCError{Code: gp.CodeLimit, Message: "Canvas scene exceeds 4 MiB"}
		}
		if len(raw) == 0 || string(raw) == "null" {
			return errors.New("empty canvas reply")
		}
		return nil
	case gp.MethodSurfaceBitmapRender:
		if len(raw) > gp.MaxBitmapJSONBytes {
			return &gp.RPCError{Code: gp.CodeLimit, Message: "Bitmap render response exceeds 4 MiB"}
		}
		if len(raw) == 0 || string(raw) == "null" {
			return errors.New("empty bitmap reply")
		}
		return nil
	}
	if len(raw) == 0 || len(raw) > gp.MaxViewBytes || string(raw) == "null" {
		return fmt.Errorf("invalid %s response size or body", method)
	}
	switch method {
	case gp.MethodSurfaceOpen, gp.MethodSurfaceLoad, gp.MethodSurfaceView, gp.MethodSurfaceEvent, gp.MethodSurfaceStatus:
		var fields struct {
			Status           string
			NextOffset       *int64
			Revision         *uint64
			CanUndo, CanRedo *bool
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		if method == gp.MethodSurfaceOpen && fields.Status == "loading" {
			return nil
		}
		if method == gp.MethodSurfaceLoad {
			if fields.NextOffset == nil {
				return errors.New("missing snapshot offset")
			}
			if fields.Status == "loading" {
				return nil
			}
		}
		if fields.Revision == nil || method != gp.MethodSurfaceView && (fields.CanUndo == nil || fields.CanRedo == nil) {
			return fmt.Errorf("missing %s state fields", method)
		}
	}
	return nil
}

func (s *EditorSession) Renderer() string {
	if s.web != nil {
		return "webview"
	}
	return "native"
}

// AvailableRenderers returns all compatible renderer kinds ("native", "webview")
// negotiated for this session's provider in manifest order.
func (s *EditorSession) AvailableRenderers() []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.availableRenderers)
}
func (s *EditorSession) WebResources() *WebResources {
	if s.web == nil || !s.Alive() {
		return nil
	}
	if page := s.pageOverride.Load(); page != nil {
		return page
	}
	return s.web
}
func (s *EditorSession) ReadOnly() bool { return s.readOnly }

func (s *EditorSession) State() gp.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Alive never waits on an editor RPC. Check it again on the UI delivery turn.
func (s *EditorSession) Alive() bool {
	if s == nil || s.stopped.Load() || (!s.manager.current(s.owner) && !s.manager.preparing(s.owner)) || s.panel && !s.workspaceCurrent() {
		return false
	}
	p := s.owner.instance
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.activeLocked(s.cmd) && p.state == StateRunning
}

func (s *EditorSession) call(ctx context.Context, method string, params, out any) error {
	if !s.Alive() {
		return errInstanceRetired
	}
	err := s.owner.instance.callProcess(ctx, s.cmd, method, params, out, nil)
	if err == nil && !s.Alive() {
		return errInstanceRetired
	}
	return err
}

func (s *EditorSession) View(ctx context.Context, id string) (gp.ViewResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var v gp.ViewResult
	if !gp.ValidSurfaceID(id) {
		return v, errors.New("invalid editor view ID")
	}
	s.cancelPageReadsLocked(id)
	req := gp.ViewRequest{SessionID: s.id, ViewID: id, Revision: s.state.Revision}
	if err := s.call(ctx, gp.MethodSurfaceView, req, &v); err != nil {
		return gp.ViewResult{}, err
	}
	if err := gp.ValidateSurfaceViewWithCapabilities(v, s.Renderer(), s.renderCaps); err != nil {
		return gp.ViewResult{}, err
	}
	if !s.grid && gp.HasGrid(v.Root) {
		return gp.ViewResult{}, &gp.RPCError{Code: gp.CodeUnsupported, Message: "Grid was not declared and negotiated"}
	}
	previous, attached := s.views[id]
	if v.Revision != s.state.Revision || !attached && v.ViewVersion != 1 || v.ViewVersion < previous.ViewVersion {
		return gp.ViewResult{}, errors.New("stale editor view")
	}
	if err := gp.CheckCanvasSceneVersions(s.canvasVersions[id], v.Root); err != nil {
		return gp.ViewResult{}, err
	}
	if err := gp.CheckBitmapFrameSeqs(s.bitmapSeqs[id], v.Root); err != nil {
		return gp.ViewResult{}, err
	}
	s.views[id] = v
	if cv := gp.CollectCanvasSceneVersions(v.Root); len(cv) > 0 {
		if s.canvasVersions == nil {
			s.canvasVersions = make(map[string]map[string]uint64)
		}
		if s.canvasVersions[id] == nil {
			s.canvasVersions[id] = make(map[string]uint64)
		}
		for nodeID, ver := range cv {
			s.canvasVersions[id][nodeID] = max(s.canvasVersions[id][nodeID], ver)
		}
	}
	if bs := gp.CollectBitmapFrameSeqs(v.Root); len(bs) > 0 {
		if s.bitmapSeqs == nil {
			s.bitmapSeqs = make(map[string]map[string]uint64)
		}
		if s.bitmapSeqs[id] == nil {
			s.bitmapSeqs[id] = make(map[string]uint64)
		}
		for nodeID, seq := range bs {
			s.bitmapSeqs[id][nodeID] = max(s.bitmapSeqs[id][nodeID], seq)
		}
	}
	s.viewCount.Store(int32(len(s.views)))
	if !s.frozen.Load() {
		s.owner.hints.attach(s, id)
	}
	// Reconcile SHM buffers for bitmap nodes removed in the new view (H5).
	var removedSHM []*hostSHMBuffer
	for k, b := range s.shmBuffers {
		if k.viewID == id && findNodeByIDAndType(v.Root, k.nodeID, "bitmap") == nil {
			removedSHM = append(removedSHM, b)
			delete(s.shmBuffers, k)
		}
	}
	if len(removedSHM) > 0 {
		go func() {
			for _, b := range removedSHM {
				s.detachAndCloseSHM(b)
			}
		}()
	}
	return v, nil
}

func (s *EditorSession) Event(ctx context.Context, req gp.EventRequest) (gp.EventResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return gp.EventResult{}, ErrReloadBusy
	}
	return s.eventLocked(ctx, req)
}

func (s *EditorSession) eventLocked(ctx context.Context, req gp.EventRequest) (gp.EventResult, error) {
	var res gp.EventResult
	v, ok := s.views[req.ViewID]
	if !ok || v.Root == nil || v.Revision != s.state.Revision || req.ViewVersion != v.ViewVersion || req.BaseRevision != s.state.Revision {
		return res, &gp.RPCError{Code: gp.CodeStale, Message: "stale document or view"}
	}
	if s.panel && (req.Type == "undo" || req.Type == "redo") {
		return res, &gp.RPCError{Code: gp.CodeForbidden, Message: "Panels have no file history"}
	}
	if err := gp.ValidateEvent(v.Root, req, s.readOnly); err != nil {
		return res, err
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	s.cancelPageReadsLocked("")
	req.SessionID, req.OpID = s.id, randomHex(16)
	err := s.call(ctx, gp.MethodSurfaceEvent, req, &res)
	if err != nil {
		var rpc *gp.RPCError
		if errors.As(err, &rpc) {
			if rpc.Code == gp.CodeExpired {
				s.stopped.Store(true)
			}
			return gp.EventResult{}, err
		}
		// No reliable reply. A timeout is not proof that the edit failed.
		res, err = s.reconcile(req, err)
		if err != nil {
			return gp.EventResult{}, err
		}
	}
	changed := res.StateID != s.state.StateID
	grid := s.grid && gp.HasGrid(v.Root)
	hasCanvas := gp.HasCanvas(v.Root)
	hasBitmap := gp.HasBitmap(v.Root)
	remapped := (req.Type == "grid.sort" || req.Type == "grid.filter") && res.Refresh != "none"
	if res.OpID != req.OpID || !validEditorState(res.State) || gp.ValidateEffectsForTree(v.Root, req, res.RequestedEffects(), s.caps) != nil ||
		changed && (s.panel || gp.IsReadOnlyEvent(v.Root, req, s.readOnly) || res.Revision != s.state.Revision+1) ||
		!changed && res.State != s.state ||
		res.Refresh != "none" && res.Refresh != "view" && res.Refresh != "data" ||
		remapped && v.ViewVersion == 1<<53-1 ||
		(remapped || grid && res.ViewVersion > v.ViewVersion) && res.Refresh != "view" ||
		res.ViewVersion != 0 && (res.ViewVersion < v.ViewVersion || res.ViewVersion > 1<<53-1) {
		s.stopped.Store(true)
		return gp.EventResult{}, errors.New("inconsistent editor result, reopen from recovery")
	}
	s.state = res.State
	s.revision.Store(res.Revision)
	s.rememberEffects(req, res)
	if res.Refresh == "data" && grid && !hasCanvas && !hasBitmap {
		// A data-only update keeps this mapping valid. Other splits must
		// independently confirm their own mapping at the new revision.
		v.Revision = res.Revision
		s.views[req.ViewID] = v
	} else if res.ViewVersion > v.ViewVersion || res.Refresh != "none" {
		if remapped {
			v.ViewVersion++
		}
		v.ViewVersion = max(v.ViewVersion, res.ViewVersion)
		v.Root = nil
		s.views[req.ViewID] = v
	}
	return res, nil
}

func (s *EditorSession) reconcile(req gp.EventRequest, original error) (gp.EventResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		var status gp.StatusResult
		err := s.call(ctx, gp.MethodSurfaceStatus, gp.StatusRequest{SessionID: s.id, OpID: req.OpID}, &status)
		if err != nil {
			break
		}
		switch status.Operation {
		case "applied":
			return gp.EventResult{State: status.State, OpID: req.OpID, Refresh: "view"}, nil
		case "rejected":
			if status.State == s.state {
				return gp.EventResult{}, original
			}
		case "pending":
			select {
			case <-time.After(75 * time.Millisecond):
				continue
			case <-ctx.Done():
			}
		}
		break
	}
	s.stopped.Store(true)
	return gp.EventResult{}, fmt.Errorf("editor operation uncertain, reopen from recovery: %w", original)
}

func (s *EditorSession) Detach(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return ErrReloadBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, ok := s.views[id]; !ok {
		return nil
	}
	s.cancelPageReadsLocked(id)
	var res gp.OKResult
	if err := s.call(ctx, gp.MethodSurfaceDetach, gp.DetachRequest{SessionID: s.id, ViewID: id}, &res); err != nil {
		return err
	}
	if !res.OK {
		return errors.New("plugin did not detach editor view")
	}
	delete(s.views, id)
	delete(s.canvasVersions, id)
	delete(s.bitmapSeqs, id)
	for k, b := range s.shmBuffers {
		if k.viewID == id {
			b.close()
			delete(s.shmBuffers, k)
		}
	}
	s.viewCount.Store(int32(len(s.views)))
	s.owner.hints.detach(s, id)
	if s.batch != nil && s.batch.view == id {
		s.batch = nil
	}
	return nil
}

// Retire immediately revokes authority after the UI has dealt with dirty
// state. Close can then perform bounded remote cleanup off the UI thread.
func (s *EditorSession) Retire() {
	s.stopped.Store(true)
	s.owner.hints.detach(s, "")
	if s.stopPages != nil {
		s.stopPages()
	}
	s.closeSHMBuffersForView("", false)
	s.manager.mu.Lock()
	delete(s.manager.editorSessions, s)
	s.manager.mu.Unlock()
	s.releasePackage()
}

func (s *EditorSession) Close(ctx context.Context, reason string) error {
	s.Retire()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.views = nil
	// Cleanup remains possible for a session whose last result was invalid.
	if !s.manager.current(s.owner) {
		return nil
	}
	var res gp.OKResult
	err := s.owner.instance.callProcess(ctx, s.cmd, gp.MethodSurfaceClose, gp.CloseRequest{SessionID: s.id, Reason: reason}, &res, nil)
	if err == nil && !res.OK {
		return errors.New("plugin did not close editor session")
	}
	return err
}
