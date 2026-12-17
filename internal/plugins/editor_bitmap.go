package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"slices"
	"time"

	gp "gode/pkg/godeplugin"
)

// BitmapFrame is returned by EditorSession.RenderBitmapFrame. When SHM
// transport succeeds, RGBA holds a freshly copied immutable snapshot; when
// inline PNG transport is used (or SHM falls back), PNGData holds the raw PNG.
type BitmapFrame struct {
	RGBA      *image.RGBA
	PNGData   []byte
	Width     int
	Height    int
	Transport string
}

// RenderBitmapFrame fetches a bitmap frame using ui.bitmap.shm/1 when negotiated
// and available, seamlessly falling back to ui.bitmap/1 inline PNG otherwise.
func (s *EditorSession) RenderBitmapFrame(ctx context.Context, req gp.BitmapRenderRequest) (BitmapFrame, error) {
	if s.frozen.Load() {
		return BitmapFrame{}, ErrReloadBusy
	}
	if !slices.Contains(s.renderCaps, gp.CapabilityBitmap) {
		return BitmapFrame{}, &gp.RPCError{Code: gp.CodeUnsupported, Message: "Bitmap is not available to this provider"}
	}
	if req.SessionID != "" && req.SessionID != s.id {
		return BitmapFrame{}, &gp.RPCError{Code: gp.CodeForbidden, Message: "Foreign bitmap session"}
	}
	req.SessionID = s.id
	// Validate request against current view/node/frameSeq BEFORE allocating SHM (H3).
	if err := gp.ValidateBitmapRequest(req); err != nil {
		return BitmapFrame{}, err
	}
	s.mu.Lock()
	view, ok := s.views[req.ViewID]
	if s.frozen.Load() {
		s.mu.Unlock()
		return BitmapFrame{}, ErrReloadBusy
	}
	if !ok || view.Root == nil || view.Revision != s.state.Revision || req.Revision != view.Revision || req.ViewVersion != view.ViewVersion {
		s.mu.Unlock()
		return BitmapFrame{}, &gp.RPCError{Code: gp.CodeStale, Message: "Bitmap view or document has changed"}
	}
	node := findNodeByIDAndType(view.Root, req.NodeID, "bitmap")
	if node == nil || node.Props.Bitmap == nil {
		s.mu.Unlock()
		return BitmapFrame{}, &gp.RPCError{Code: gp.CodeValidation, Message: "Unknown bitmap node"}
	}
	if node.Props.Bitmap.FrameSeq != req.FrameSeq {
		s.mu.Unlock()
		return BitmapFrame{}, &gp.RPCError{Code: gp.CodeStale, Message: "Bitmap frameSeq has changed"}
	}
	s.mu.Unlock()

	if s.hasBitmapSHM() {
		needBytes := req.PixelWidth * req.PixelHeight * 4
		buf, err := s.ensureSHMBuffer(ctx, req.ViewID, req.NodeID, needBytes)
		if err == nil {
			slot, serr := buf.acquireWriteSlot()
			if serr == nil {
				key := shmBufferKey{viewID: req.ViewID, nodeID: req.NodeID}
				shmReq := req
				shmReq.Transport = gp.BitmapTransportSHM
				shmReq.BufferID = buf.bufferID
				shmReq.Slot = slot
				res, rerr := s.RenderBitmap(ctx, shmReq)
				if rerr != nil {
					buf.releaseWriteSlot(slot)
					var rpc *gp.RPCError
					// Retire damaged/detached SHM buffers and fall back to inline PNG;
					// propagate stale/busy/canceled directly to caller (H6).
					if errors.As(rerr, &rpc) && (rpc.Code == gp.CodeUnsupported || rpc.Code == gp.CodeLimit || rpc.Code == gp.CodeExpired) {
						s.retireSHMBuffer(key, buf)
					} else {
						return BitmapFrame{}, rerr
					}
				} else if res.Transport == gp.BitmapTransportSHM {
					rgba, readErr := buf.markReadyAndRead(slot, res.Width, res.Height)
					if readErr == nil {
						return BitmapFrame{
							RGBA:      rgba,
							Width:     res.Width,
							Height:    res.Height,
							Transport: gp.BitmapTransportSHM,
						}, nil
					}
					s.retireSHMBuffer(key, buf)
				} else {
					buf.releaseWriteSlot(slot)
					s.retireSHMBuffer(key, buf)
				}
			}
		} else {
			// Propagate cancellation / stale / busy errors; fall back to inline PNG on
			// transport unsupported / quota / platform errors.
			var rpc *gp.RPCError
			if errors.Is(err, context.Canceled) || errors.Is(err, ErrReloadBusy) ||
				(errors.As(err, &rpc) && (rpc.Code == gp.CodeStale || rpc.Code == gp.CodeBusy)) {
				return BitmapFrame{}, err
			}
		}
	}
	inlineReq := req
	inlineReq.Transport = gp.BitmapTransportInlinePNG
	inlineReq.BufferID = ""
	inlineReq.Slot = 0
	res, err := s.RenderBitmap(ctx, inlineReq)
	if err != nil {
		return BitmapFrame{}, err
	}
	return BitmapFrame{
		PNGData:   res.PNGData,
		Width:     res.Width,
		Height:    res.Height,
		Transport: gp.BitmapTransportInlinePNG,
	}, nil
}

// RenderBitmap requests a validated raster frame for a ui.bitmap/1 node in the
// given view. At most 1 render is permitted in flight per (view, node), and
// in-flight renders are automatically canceled on mutation, view refresh, or detach.
func (s *EditorSession) RenderBitmap(ctx context.Context, req gp.BitmapRenderRequest) (gp.BitmapRenderResult, error) {
	var empty gp.BitmapRenderResult
	if s.frozen.Load() {
		return empty, ErrReloadBusy
	}
	if !slices.Contains(s.renderCaps, gp.CapabilityBitmap) {
		return empty, &gp.RPCError{Code: gp.CodeUnsupported, Message: "Bitmap is not available to this provider"}
	}
	if req.SessionID != "" && req.SessionID != s.id {
		return empty, &gp.RPCError{Code: gp.CodeForbidden, Message: "Foreign bitmap session"}
	}
	req.SessionID = s.id
	if err := gp.ValidateBitmapRequest(req); err != nil {
		return empty, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.pageContext, cancel)
	defer stop()

	read := &editorPageRead{kind: "bitmap", view: req.ViewID, node: req.NodeID, cancel: cancel}
	s.mu.Lock()
	if s.frozen.Load() {
		s.mu.Unlock()
		return empty, ErrReloadBusy
	}
	view, ok := s.views[req.ViewID]
	stale := &gp.RPCError{Code: gp.CodeStale, Message: "Bitmap view or document has changed"}
	if !ok || view.Root == nil || view.Revision != s.state.Revision || req.Revision != view.Revision || req.ViewVersion != view.ViewVersion {
		s.mu.Unlock()
		return empty, stale
	}
	node := findNodeByIDAndType(view.Root, req.NodeID, "bitmap")
	if node == nil || node.Props.Bitmap == nil {
		s.mu.Unlock()
		return empty, &gp.RPCError{Code: gp.CodeValidation, Message: "Unknown bitmap node"}
	}
	if node.Props.Bitmap.FrameSeq != req.FrameSeq {
		s.mu.Unlock()
		return empty, stale
	}
	for other := range s.readers {
		if other.kind == "bitmap" && other.view == req.ViewID && other.node == req.NodeID {
			s.mu.Unlock()
			return empty, &gp.RPCError{Code: gp.CodeBusy, Message: "Bitmap render already in flight for this node"}
		}
	}
	if s.readers == nil {
		s.readers = make(map[*editorPageRead]struct{})
	}
	s.readers[read] = struct{}{}
	s.mu.Unlock()

	var raw json.RawMessage
	var err error
	for attempt := 0; ; attempt++ {
		err = s.call(ctx, gp.MethodSurfaceBitmapRender, req, &raw)
		var rpc *gp.RPCError
		if !errors.As(err, &rpc) || rpc.Code != gp.CodeBusy || attempt >= 4 {
			break
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After((25 * time.Millisecond) << attempt):
			continue
		}
		break
	}
	var res gp.BitmapRenderResult
	if err == nil && ctx.Err() == nil {
		res, err = gp.DecodeBitmapRenderResult(req, raw)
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
	return res, nil
}
