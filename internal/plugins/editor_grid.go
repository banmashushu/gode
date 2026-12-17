package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	gp "gode/pkg/godeplugin"
)

type editorPageRead struct {
	kind   string
	view   string
	node   string
	cancel context.CancelFunc
}

func (s *EditorSession) cancelPageReadsLocked(view string) {
	for read := range s.readers {
		if view == "" || read.view == view {
			read.cancel()
		}
	}
}

// Query reads a rectangle from the view the user actually saw. Only the
// short registration and delivery checks use the model lock. A second page
// can be in flight while the first is waiting on the provider or decoding.
func (s *EditorSession) Query(ctx context.Context, req gp.RangeRequest) (gp.RangeResult, error) {
	var empty gp.RangeResult
	if s.frozen.Load() {
		return empty, ErrReloadBusy
	}
	if !s.grid {
		return empty, &gp.RPCError{Code: gp.CodeUnsupported, Message: "Grid is not available to this provider"}
	}
	if req.SessionID != "" && req.SessionID != s.id {
		return empty, &gp.RPCError{Code: gp.CodeForbidden, Message: "Foreign grid session"}
	}
	req.SessionID = s.id
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.pageContext, cancel)
	defer stop()

	read := &editorPageRead{kind: "grid", view: req.ViewID, cancel: cancel}
	s.mu.Lock()
	view, ok := s.views[req.ViewID]
	stale := &gp.RPCError{Code: gp.CodeStale, Message: "Grid view or document has changed"}
	if !ok || view.Root == nil || view.Revision != s.state.Revision || req.Revision != view.Revision || req.ViewVersion != view.ViewVersion {
		s.mu.Unlock()
		return empty, stale
	}
	if err := gp.ValidateGridQuery(view.Root, req); err != nil {
		s.mu.Unlock()
		return empty, err
	}
	count := 0
	for other := range s.readers {
		if other.kind == "grid" && other.view == req.ViewID {
			count++
		}
	}
	if count >= 2 {
		s.mu.Unlock()
		return empty, &gp.RPCError{Code: gp.CodeBusy, Message: "Too many page requests for this grid view"}
	}
	if s.readers == nil {
		s.readers = make(map[*editorPageRead]struct{})
	}
	s.readers[read] = struct{}{}
	s.mu.Unlock()

	var raw json.RawMessage
	var page gp.RangeResult
	// A canceled read can be draining in the child after the host stopped
	// waiting. Back off briefly without splitting a perfectly legal page.
	var err error
	for attempt := 0; ; attempt++ {
		err = s.call(ctx, gp.MethodSurfaceQuery, req, &raw)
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
	if err == nil && ctx.Err() == nil {
		page, err = gp.DecodeRangeResult(req, raw)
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
	return page, nil
}
