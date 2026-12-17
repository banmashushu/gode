package godeplugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"time"
)

const maxRecentOperations = 256

var errInconsistentState = &RPCError{Code: CodeExpired, Message: "Editor returned inconsistent operation state"}

// dispatch is entered only for surface requests. Status reads a small copy
// of the last confirmed state even while a plugin callback holds the gate.
func (r *editorRegistry) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var key struct {
		SessionID string `json:"sessionId"`
		ViewID    string `json:"viewId"`
	}
	if err := json.Unmarshal(raw, &key); err != nil || !ValidSurfaceID(key.SessionID) {
		return nil, viewError(CodeInvalidParams, "Invalid editor session ID")
	}
	r.mu.Lock()
	enabled := r.negotiated
	s := r.sessions[key.SessionID]
	released := s == nil && slices.Contains(r.released, key.SessionID)
	r.mu.Unlock()
	if !enabled {
		return nil, viewError(CodeUnsupported, "Editor capability not negotiated")
	}
	if err := ctx.Err(); err != nil && method != MethodSurfaceEvent {
		return nil, err
	}
	if method == MethodSurfaceOpen {
		return receive(ctx, raw, r.open)
	}
	if s == nil {
		if method == MethodSurfaceClose && released {
			return OKResult{OK: true}, nil
		}
		return nil, viewError(CodeExpired, "Unknown or expired editor session")
	}
	if method == MethodSurfaceStatus {
		return receive(ctx, raw, s.status)
	}
	if method == MethodSurfaceQuery {
		return s.query(ctx, raw)
	}
	if method == MethodSurfaceCanvas {
		return s.fetchCanvas(ctx, raw)
	}
	if method == MethodSurfaceBitmapRender {
		return s.renderBitmap(ctx, raw)
	}
	if method == MethodSurfaceEvent {
		return receive(ctx, raw, func(ctx context.Context, req EventRequest) (EventResult, error) {
			return r.event(ctx, s, req)
		})
	}
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.gate }()
	switch method {
	case MethodSurfaceClose, MethodSurfaceView, MethodSurfaceDetach, MethodSurfacePrepareSave, MethodSurfaceEffectResult:
		if err := s.waitQueries(ctx, method, key.ViewID); err != nil {
			return nil, err
		}
	}
	if method == MethodSurfaceClose {
		if !s.closed {
			if err := r.release(ctx, s); err != nil {
				return nil, err
			}
		}
		return OKResult{OK: true}, nil
	}
	if s.closed {
		return nil, viewError(CodeExpired, "Editor session already closed")
	}
	if method == MethodSurfaceLoad {
		if s.open.Mode == "panel" {
			return nil, viewError(CodeForbidden, "Panels have no document")
		}
		result, err := receive(ctx, raw, s.load)
		if err != nil && s.initial.StateID == "" {
			_ = r.release(ctx, s)
		}
		return result, err
	}
	if s.model == nil {
		return nil, viewError(CodeExpired, "Document not ready")
	}
	switch method {
	case MethodSurfaceView:
		return receive(ctx, raw, s.view)
	case MethodSurfaceEffectResult:
		return receive(ctx, raw, s.completeEffect)
	case MethodSurfacePrepareSave:
		return receive(ctx, raw, s.prepareSave)
	case MethodSurfaceReadOutput:
		return receive(ctx, raw, s.readOutput)
	case MethodSurfaceFinishSave:
		return receive(ctx, raw, s.finishSave)
	case MethodSurfaceDetach:
		return receive(ctx, raw, s.detach)
	case MethodSurfaceBitmapAttach:
		return s.attachBitmapSHM(ctx, raw)
	case MethodSurfaceBitmapDetach:
		return s.detachBitmapSHM(ctx, raw)
	default:
		return nil, viewError(CodeMethodNotFound, "Unknown editor method %q", method)
	}
}

func (s *editorSession) enter(ctx context.Context) error {
	select {
	case s.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.gate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func receive[P, R any](ctx context.Context, raw json.RawMessage, fn func(context.Context, P) (R, error)) (any, error) {
	var p P
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, viewError(CodeInvalidParams, "Invalid editor parameters: %v", err)
	}
	return fn(ctx, p)
}

// release runs with the session gate held or after all handlers have exited.
func (r *editorRegistry) release(ctx context.Context, s *editorSession) error {
	s.closed = true
	s.statusMu.Lock()
	s.state = State{}
	s.statusMu.Unlock()
	r.mu.Lock()
	delete(r.sessions, s.open.SessionID)
	r.released = appendRecent(r.released, s.open.SessionID)
	r.mu.Unlock()
	s.detachViewSHMBuffers("")
	if s.output != nil {
		s.output.data.discard()
	}
	defer s.source.discard()
	if s.model != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return s.model.Close(cleanup)
	}
	return nil
}

// shutdown is called after Serve has canceled and joined every request.
func (r *editorRegistry) shutdown(ctx context.Context) {
	r.mu.Lock()
	r.negotiated = false
	r.mu.Unlock()
	for _, s := range r.sessions {
		_ = r.release(ctx, s)
	}
}

func appendRecent[T any](items []T, item T) []T {
	if len(items) == maxRecentOperations {
		items = items[1:]
	}
	return append(items, item)
}

func (s *editorSession) status(_ context.Context, req StatusRequest) (StatusResult, error) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	if s.state.StateID == "" {
		return StatusResult{}, viewError(CodeExpired, "No active document")
	}
	res := StatusResult{State: s.state}
	if req.OpID != "" {
		if !ValidSurfaceID(req.OpID) {
			return StatusResult{}, viewError(CodeInvalidParams, "Invalid operation ID")
		}
		res.Operation = "unknown"
		if s.pending[req.OpID] != nil {
			res.Operation = "pending"
		} else if op := s.operation(req.OpID); op != nil {
			res.Operation = "applied"
			if op.err != nil {
				res.Operation = "rejected"
			}
		}
	}
	return res, nil
}

func (s *editorSession) operation(id string) *editorOperation {
	for i := len(s.recent) - 1; i >= 0; i-- {
		if s.recent[i].id == id {
			return s.recent[i]
		}
	}
	return nil
}

func (s *editorSession) view(ctx context.Context, req ViewRequest) (ViewResult, error) {
	if !ValidSurfaceID(req.ViewID) {
		return ViewResult{}, viewError(CodeInvalidParams, "Invalid view ID")
	}
	if req.Revision != s.state.Revision {
		return ViewResult{}, viewError(CodeStale, "Stale document revision")
	}
	previous, exists := s.views[req.ViewID]
	if !exists && len(s.views) >= 64 {
		return ViewResult{}, viewError(CodeLimit, "Too many views")
	}
	v, err := s.model.View(ctx, req)
	if err != nil {
		return ViewResult{}, err
	}
	if err = ValidateSurfaceViewWithCapabilities(v, s.open.Renderer, s.renderCaps); err != nil {
		return ViewResult{}, err
	}
	if _, ok := s.model.(DataProvider); HasGrid(v.Root) && (!s.grid || !ok) {
		return ViewResult{}, viewError(CodeUnsupported, "Grid requires negotiated ui.grid/1 and a data provider")
	}
	if _, ok := s.model.(CanvasProvider); HasCanvas(v.Root) && (!slices.Contains(s.renderCaps, CapabilityCanvas) || !ok) {
		return ViewResult{}, viewError(CodeUnsupported, "Canvas requires negotiated ui.canvas/1 and a canvas provider")
	}
	if _, ok := s.model.(BitmapProvider); HasBitmap(v.Root) && (!slices.Contains(s.renderCaps, CapabilityBitmap) || !ok) {
		return ViewResult{}, viewError(CodeUnsupported, "Bitmap requires negotiated ui.bitmap/1 and a bitmap provider")
	}
	if v.Revision != req.Revision || !exists && v.ViewVersion != 1 || v.ViewVersion < previous.ViewVersion {
		return ViewResult{}, viewError(CodeStale, "Invalid view version")
	}
	if err := CheckCanvasSceneVersions(s.canvasVersions[req.ViewID], v.Root); err != nil {
		return ViewResult{}, err
	}
	if err := CheckBitmapFrameSeqs(s.bitmapSeqs[req.ViewID], v.Root); err != nil {
		return ViewResult{}, err
	}
	// The provider may reuse its tree on a subsequent call. Freeze the
	// validated controls before response encoding runs outside the gate.
	root := cloneControl(*v.Root)
	v.Root = &root
	s.views[req.ViewID] = v
	if cv := CollectCanvasSceneVersions(v.Root); len(cv) > 0 {
		if s.canvasVersions == nil {
			s.canvasVersions = make(map[string]map[string]uint64)
		}
		if s.canvasVersions[req.ViewID] == nil {
			s.canvasVersions[req.ViewID] = make(map[string]uint64)
		}
		for nodeID, ver := range cv {
			s.canvasVersions[req.ViewID][nodeID] = max(s.canvasVersions[req.ViewID][nodeID], ver)
		}
	}
	if bs := CollectBitmapFrameSeqs(v.Root); len(bs) > 0 {
		if s.bitmapSeqs == nil {
			s.bitmapSeqs = make(map[string]map[string]uint64)
		}
		if s.bitmapSeqs[req.ViewID] == nil {
			s.bitmapSeqs[req.ViewID] = make(map[string]uint64)
		}
		for nodeID, seq := range bs {
			s.bitmapSeqs[req.ViewID][nodeID] = max(s.bitmapSeqs[req.ViewID][nodeID], seq)
		}
	}
	return v, nil
}

func cloneControl(n Node) Node {
	n.Props.Data = slices.Clone(n.Props.Data)
	n.Events = slices.Clone(n.Events)
	n.Props.Options = slices.Clone(n.Props.Options)
	n.Props.Items = slices.Clone(n.Props.Items)
	cloneWidgetProps(&n.Props)
	n.Children = slices.Clone(n.Children)
	for i := range n.Children {
		n.Children[i] = cloneControl(n.Children[i])
	}
	return n
}

func (s *editorSession) detach(ctx context.Context, req DetachRequest) (OKResult, error) {
	if _, ok := s.views[req.ViewID]; !ok {
		return OKResult{}, viewError(CodeExpired, "Unknown view")
	}
	if d, ok := s.model.(ViewDetacher); ok {
		if err := d.Detach(ctx, req); err != nil {
			return OKResult{}, err
		}
	}
	delete(s.views, req.ViewID)
	delete(s.canvasVersions, req.ViewID)
	delete(s.bitmapSeqs, req.ViewID)
	s.detachViewSHMBuffers(req.ViewID)
	s.effects = slices.DeleteFunc(s.effects, func(e effectReceipt) bool { return e.key.view == req.ViewID })
	return OKResult{OK: true}, nil
}

func (r *editorRegistry) event(ctx context.Context, s *editorSession, req EventRequest) (EventResult, error) {
	if !ValidSurfaceID(req.OpID) || !ValidSurfaceID(req.ViewID) {
		return EventResult{}, viewError(CodeInvalidParams, "Invalid operation or view ID")
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return EventResult{}, err
	}
	op := &editorOperation{id: req.OpID, digest: sha256.Sum256(encoded), done: make(chan struct{})}
	// Record the operation before waiting for the gate. A timeout in the
	// queue must be distinguishable from a lost or already applied edit.
	s.statusMu.Lock()
	if s.state.StateID == "" {
		s.statusMu.Unlock()
		return EventResult{}, viewError(CodeExpired, "No active document")
	}
	prev := s.pending[req.OpID]
	if prev == nil {
		prev = s.operation(req.OpID)
	}
	if prev != nil {
		s.statusMu.Unlock()
		if prev.digest != op.digest {
			return EventResult{}, viewError(CodeValidation, "Operation ID reused with different parameters")
		}
		select {
		case <-prev.done:
		case <-ctx.Done():
			return EventResult{}, ctx.Err()
		}
		if prev.err != nil {
			return EventResult{}, prev.err
		}
		return prev.result, nil
	}
	if s.pending == nil {
		s.pending = make(map[string]*editorOperation)
	}
	s.pending[req.OpID] = op
	s.statusMu.Unlock()

	if err = s.enter(ctx); err == nil {
		defer func() { <-s.gate }()
		if s.closed {
			err = viewError(CodeExpired, "Editor session already closed")
		} else {
			op.result, err = s.apply(ctx, req)
			if err == errInconsistentState {
				_ = r.release(ctx, s)
			}
		}
	}
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	delete(s.pending, req.OpID)
	if err != nil {
		_, op.err = wrapResult(nil, err)
	} else {
		s.state = op.result.State
	}
	s.recent = appendRecent(s.recent, op)
	close(op.done)
	return op.result, err
}

func (s *editorSession) apply(ctx context.Context, req EventRequest) (EventResult, error) {
	v, ok := s.views[req.ViewID]
	if !ok {
		return EventResult{}, viewError(CodeExpired, "Unknown view")
	}
	if s.output != nil {
		return EventResult{}, viewError(CodeConflict, "Document is frozen for saving")
	}
	// The control tree itself must be current. A split can still have
	// controls from before another split advanced the document revision.
	if v.Root == nil || v.Revision != s.state.Revision || req.BaseRevision != s.state.Revision || req.ViewVersion != v.ViewVersion {
		return EventResult{}, viewError(CodeStale, "Stale document or view version")
	}
	if err := ValidateEvent(v.Root, req, s.open.Mode == "read"); err != nil {
		return EventResult{}, err
	}
	if s.open.Mode == "panel" && (req.Type == "undo" || req.Type == "redo") {
		return EventResult{}, viewError(CodeForbidden, "Panels have no document history")
	}
	if err := s.waitQueries(ctx, MethodSurfaceEvent, req.ViewID); err != nil {
		return EventResult{}, err
	}
	res, err := s.model.Event(ctx, req)
	if err != nil {
		return EventResult{}, err
	}
	if res.OpID == "" {
		res.OpID = req.OpID
	}
	changed := res.StateID != s.state.StateID
	if effects := res.RequestedEffects(); len(effects) > 0 {
		_, receiver := s.model.(EffectReceiver)
		if !receiver || ValidateEffectsForTree(v.Root, req, effects, s.caps) != nil {
			return EventResult{}, errInconsistentState
		}
		copyEffects := EffectList(slices.Clone(effects))
		res.Effects = &copyEffects
		for i, e := range effects {
			copyEffects[i].Extensions = slices.Clone(e.Extensions)
			s.effects = appendRecent(s.effects, effectReceipt{key: effectKey{req.ViewID, req.OpID, e.ID}})
		}
	}
	grid := s.grid && HasGrid(v.Root)
	hasCanvas := HasCanvas(v.Root)
	hasBitmap := HasBitmap(v.Root)
	remapped := gridViewEvent(req.Type) && res.Refresh != "none"
	if res.OpID != req.OpID || !ValidSurfaceID(res.StateID) || res.Revision > 1<<53-1 ||
		changed && (IsReadOnlyEvent(v.Root, req, s.open.Mode != "edit") || res.Revision != s.state.Revision+1) ||
		!changed && res.State != s.state ||
		res.Refresh != "none" && res.Refresh != "data" && res.Refresh != "view" ||
		remapped && v.ViewVersion == 1<<53-1 ||
		(remapped || grid && res.ViewVersion > v.ViewVersion) && res.Refresh != "view" ||
		res.ViewVersion != 0 && (res.ViewVersion < v.ViewVersion || res.ViewVersion > 1<<53-1) {
		// A successful callback with an invalid state may already have
		// mutated its model. Never serialize it as the last confirmed state.
		return EventResult{}, errInconsistentState
	}
	if res.Refresh == "data" && grid && !hasCanvas && !hasBitmap {
		// Only the initiating view confirmed its mapping at this revision.
		// Other splits must refresh before reading or editing again.
		v.Revision = res.Revision
		s.views[req.ViewID] = v
	} else if res.ViewVersion > v.ViewVersion || res.Refresh != "none" {
		// Sort and filter invalidate the old coordinate mapping even if the
		// acknowledgement omits the version. Never reattach an old page.
		if remapped {
			v.ViewVersion++
		}
		v.ViewVersion = max(v.ViewVersion, res.ViewVersion)
		v.Root = nil
		s.views[req.ViewID] = v
	}
	return res, nil
}
