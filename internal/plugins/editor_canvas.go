package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	gp "gode/pkg/godeplugin"
)

// Canvas fetches the validated 2D vector scene for a ui.canvas/1 node in the
// given view. At most 2 concurrent reads are permitted per view, and reads are
// automatically canceled on any document mutation, view refresh, or detach.
func (s *EditorSession) Canvas(ctx context.Context, req gp.CanvasRequest) (gp.CanvasScene, error) {
	var empty gp.CanvasScene
	if s.frozen.Load() {
		return empty, ErrReloadBusy
	}
	if !slices.Contains(s.renderCaps, gp.CapabilityCanvas) {
		return empty, &gp.RPCError{Code: gp.CodeUnsupported, Message: "Canvas is not available to this provider"}
	}
	if req.SessionID != "" && req.SessionID != s.id {
		return empty, &gp.RPCError{Code: gp.CodeForbidden, Message: "Foreign canvas session"}
	}
	req.SessionID = s.id
	if err := gp.ValidateCanvasRequest(req); err != nil {
		return empty, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.pageContext, cancel)
	defer stop()

	read := &editorPageRead{kind: "canvas", view: req.ViewID, cancel: cancel}
	s.mu.Lock()
	if s.frozen.Load() {
		s.mu.Unlock()
		return empty, ErrReloadBusy
	}
	view, ok := s.views[req.ViewID]
	stale := &gp.RPCError{Code: gp.CodeStale, Message: "Canvas view or document has changed"}
	if !ok || view.Root == nil || view.Revision != s.state.Revision || req.Revision != view.Revision || req.ViewVersion != view.ViewVersion {
		s.mu.Unlock()
		return empty, stale
	}
	node := findNodeByIDAndType(view.Root, req.NodeID, "canvas")
	if node == nil || node.Props.Canvas == nil {
		s.mu.Unlock()
		return empty, &gp.RPCError{Code: gp.CodeValidation, Message: "Unknown canvas node"}
	}
	if node.Props.Canvas.SceneVersion != req.SceneVersion {
		s.mu.Unlock()
		return empty, stale
	}
	count := 0
	for other := range s.readers {
		if other.kind == "canvas" && other.view == req.ViewID {
			count++
		}
	}
	if count >= 2 {
		s.mu.Unlock()
		return empty, &gp.RPCError{Code: gp.CodeBusy, Message: "Too many read requests for this view"}
	}
	if s.readers == nil {
		s.readers = make(map[*editorPageRead]struct{})
	}
	s.readers[read] = struct{}{}
	s.mu.Unlock()

	var raw json.RawMessage
	var err error
	for attempt := 0; ; attempt++ {
		err = s.call(ctx, gp.MethodSurfaceCanvas, req, &raw)
		var rpc *gp.RPCError
		if !errors.As(err, &rpc) || rpc.Code != gp.CodeBusy || attempt >= 4 {
			break
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After((20 * time.Millisecond) << attempt):
			continue
		}
		break
	}
	var scene gp.CanvasScene
	if err == nil && ctx.Err() == nil {
		scene, err = gp.DecodeCanvasScene(req, raw)
	}

	s.mu.Lock()
	delete(s.readers, read)
	current := s.views[req.ViewID]
	valid := !s.closed && current.Root == view.Root && current.ViewVersion == req.ViewVersion && current.Revision == req.Revision && s.state.Revision == req.Revision
	s.mu.Unlock()
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil {
		return empty, err
	}
	if !valid || !s.Alive() {
		return empty, stale
	}
	return scene, nil
}

func findNodeByIDAndType(n *gp.Node, id, typ string) *gp.Node {
	if n == nil {
		return nil
	}
	if n.ID == id && n.Type == typ {
		return n
	}
	for i := range n.Children {
		if got := findNodeByIDAndType(&n.Children[i], id, typ); got != nil {
			return got
		}
	}
	return nil
}
