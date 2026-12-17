package godeplugin

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	MaxBitmapDim             = 4096
	MaxBitmapPixels          = 4_194_304 // 2048*2048
	MaxBitmapFrameBytes      = MaxBitmapPixels * 4
	MaxBitmapInlinePNG       = 2 << 20
	BitmapTransportInlinePNG = "inline-png"
)

// BitmapProvider is implemented by sessions that render a native ui.bitmap/1 node.
// The SDK allocates a premultiplied *image.RGBA buffer matching the host's requested
// pixel dimensions and encodes or transfers the rendered pixels transparently.
// RenderBitmap is read-only and at most 1 call is in flight per (view, node).
type BitmapProvider interface {
	RenderBitmap(ctx context.Context, req BitmapRenderRequest, dst *image.RGBA) (BitmapFrameMeta, error)
}

// BitmapFrameMeta carries optional metadata returned by RenderBitmap.
// Zero Width/Height defaults to dst.Bounds().Dx() / dst.Bounds().Dy().
type BitmapFrameMeta struct {
	Width  int
	Height int
}

type BitmapProps struct {
	Label       string  `json:"label,omitempty"`
	Fit         string  `json:"fit,omitempty"` // "", "contain", "cover", "fill", "native"
	Pixelated   bool    `json:"pixelated,omitempty"`
	Interactive bool    `json:"interactive,omitempty"`
	FrameSeq    uint64  `json:"frameSeq"`
	MinWidth    float32 `json:"minWidth,omitempty"`
	MinHeight   float32 `json:"minHeight,omitempty"`
}

type BitmapRenderRequest struct {
	SessionID     string  `json:"sessionId"`
	ViewID        string  `json:"viewId"`
	NodeID        string  `json:"nodeId"`
	Revision      uint64  `json:"revision"`
	ViewVersion   uint64  `json:"viewVersion"`
	FrameSeq      uint64  `json:"frameSeq"`
	LogicalWidth  float32 `json:"logicalWidth"`
	LogicalHeight float32 `json:"logicalHeight"`
	PixelWidth    int     `json:"pixelWidth"`
	PixelHeight   int     `json:"pixelHeight"`
	Scale         float32 `json:"scale"`
	Dark          bool    `json:"dark"`
	Transport     string  `json:"transport,omitempty"`
	BufferID      string  `json:"bufferId,omitempty"`
	Slot          int     `json:"slot,omitempty"`
}

type BitmapRenderResult struct {
	SessionID   string `json:"sessionId"`
	ViewID      string `json:"viewId"`
	NodeID      string `json:"nodeId"`
	Revision    uint64 `json:"revision"`
	ViewVersion uint64 `json:"viewVersion"`
	FrameSeq    uint64 `json:"frameSeq"`
	Transport   string `json:"transport"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	PNGData     []byte `json:"pngData,omitempty"`
	BufferID    string `json:"bufferId,omitempty"`
	Slot        int    `json:"slot,omitempty"`
	ByteLength  int    `json:"byteLength,omitempty"`
}

type BitmapPointerPayload struct {
	FrameSeq uint64  `json:"frameSeq"`
	Action   string  `json:"action"` // "click", "dblclick", "contextMenu"
	Button   string  `json:"button"` // "left", "right", "middle"
	X        float32 `json:"x"`
	Y        float32 `json:"y"`
	PixelX   int     `json:"pixelX"`
	PixelY   int     `json:"pixelY"`
	Scale    float32 `json:"scale"`
}

type BitmapWheelPayload struct {
	FrameSeq uint64  `json:"frameSeq"`
	X        float32 `json:"x"`
	Y        float32 `json:"y"`
	PixelX   int     `json:"pixelX"`
	PixelY   int     `json:"pixelY"`
	DX       float32 `json:"dx"`
	DY       float32 `json:"dy"`
	Zoom     float32 `json:"zoom,omitempty"`
}

func HasBitmap(root *Node) bool {
	if root == nil {
		return false
	}
	if root.Type == "bitmap" {
		return true
	}
	for i := range root.Children {
		if HasBitmap(&root.Children[i]) {
			return true
		}
	}
	return false
}

func IsBitmapReadOnlyEvent(typ string) bool {
	return typ == "bitmap.pointer" || typ == "bitmap.wheel"
}

func bitmapReadOnlyEvent(typ string) bool {
	return IsBitmapReadOnlyEvent(typ)
}

func validateBitmapControl(n *Node) error {
	bp := n.Props.Bitmap
	if bp == nil {
		return viewError(CodeValidation, "Missing bitmap props on %s", n.ID)
	}
	switch bp.Fit {
	case "", "contain", "cover", "fill", "native":
	default:
		return viewError(CodeValidation, "Invalid bitmap fit %q on %s", bp.Fit, n.ID)
	}
	if bp.FrameSeq == 0 || bp.FrameSeq > 1<<53-1 {
		return viewError(CodeValidation, "Bitmap %s requires frameSeq >= 1", n.ID)
	}
	if bp.MinWidth != 0 && !finiteRange(float64(bp.MinWidth), 1, MaxBitmapDim) {
		return viewError(CodeValidation, "Invalid bitmap minWidth on %s", n.ID)
	}
	if bp.MinHeight != 0 && !finiteRange(float64(bp.MinHeight), 1, MaxBitmapDim) {
		return viewError(CodeValidation, "Invalid bitmap minHeight on %s", n.ID)
	}
	seen := make(map[string]bool, len(n.Events))
	for _, ev := range n.Events {
		switch ev {
		case "bitmap.pointer", "bitmap.wheel":
		default:
			return viewError(CodeValidation, "Invalid bitmap event %q on %s", ev, n.ID)
		}
		if seen[ev] {
			return viewError(CodeValidation, "Duplicate bitmap event %q on %s", ev, n.ID)
		}
		seen[ev] = true
	}
	return nil
}

func validateBitmapEvent(n *Node, event EventRequest, effectiveReadOnly bool) error {
	if n.Props.Bitmap == nil || !n.Props.Bitmap.Interactive {
		return viewError(CodeForbidden, "Bitmap %s is not interactive", n.ID)
	}
	_ = effectiveReadOnly // Pointer/wheel are allowed in read-only mode; mutations are blocked by IsReadOnlyEvent.
	switch event.Type {
	case "bitmap.pointer":
		p, err := decodeStrictBitmapPointerPayload(event.Payload)
		if err != nil || p.FrameSeq == 0 ||
			!finiteRange(float64(p.X), 0, 16384) || !finiteRange(float64(p.Y), 0, 16384) ||
			p.PixelX < 0 || p.PixelX >= MaxBitmapDim || p.PixelY < 0 || p.PixelY >= MaxBitmapDim ||
			!finiteRange(float64(p.Scale), 0.5, 8.0) {
			return viewError(CodeValidation, "Invalid bitmap.pointer payload on %s", n.ID)
		}
		switch p.Action {
		case "click", "dblclick", "contextMenu":
		default:
			return viewError(CodeValidation, "Invalid bitmap pointer action %q", p.Action)
		}
		switch p.Button {
		case "left", "right", "middle":
		default:
			return viewError(CodeValidation, "Invalid bitmap pointer button %q", p.Button)
		}
		if p.FrameSeq != n.Props.Bitmap.FrameSeq {
			return viewError(CodeStale, "Stale bitmap frameSeq on %s", n.ID)
		}
		return nil
	case "bitmap.wheel":
		p, err := decodeStrictBitmapWheelPayload(event.Payload)
		if err != nil || p.FrameSeq == 0 ||
			!finiteRange(float64(p.X), 0, 16384) || !finiteRange(float64(p.Y), 0, 16384) ||
			p.PixelX < 0 || p.PixelX >= MaxBitmapDim || p.PixelY < 0 || p.PixelY >= MaxBitmapDim ||
			!finiteRange(float64(p.DX), -32768, 32768) || !finiteRange(float64(p.DY), -32768, 32768) ||
			(p.Zoom != 0 && !finiteRange(float64(p.Zoom), 0.05, 16.0)) {
			return viewError(CodeValidation, "Invalid bitmap.wheel payload on %s", n.ID)
		}
		if p.FrameSeq != n.Props.Bitmap.FrameSeq {
			return viewError(CodeStale, "Stale bitmap frameSeq on %s", n.ID)
		}
		return nil
	default:
		return viewError(CodeForbidden, "Unsupported bitmap event %q", event.Type)
	}
}

func ValidateBitmapRequest(req BitmapRenderRequest) error {
	if !ValidSurfaceID(req.SessionID) || !ValidSurfaceID(req.ViewID) || !ValidSurfaceID(req.NodeID) ||
		req.Revision > 1<<53-1 || req.ViewVersion == 0 || req.ViewVersion > 1<<53-1 ||
		req.FrameSeq == 0 || req.FrameSeq > 1<<53-1 {
		return viewError(CodeInvalidParams, "Invalid bitmap render request identity")
	}
	if !finiteRange(float64(req.LogicalWidth), 1, 16384) || !finiteRange(float64(req.LogicalHeight), 1, 16384) ||
		!finiteRange(float64(req.Scale), 0.5, 8.0) {
		return viewError(CodeInvalidParams, "Invalid bitmap logical size or scale")
	}
	if req.PixelWidth <= 0 || req.PixelHeight <= 0 || req.PixelWidth > MaxBitmapDim || req.PixelHeight > MaxBitmapDim {
		return viewError(CodeLimit, "Bitmap pixel dimensions exceed %d", MaxBitmapDim)
	}
	if int64(req.PixelWidth)*int64(req.PixelHeight) > MaxBitmapPixels {
		return viewError(CodeLimit, "Bitmap pixel count exceeds %d", MaxBitmapPixels)
	}
	switch req.Transport {
	case "", BitmapTransportInlinePNG:
		if req.BufferID != "" || req.Slot != 0 {
			return viewError(CodeInvalidParams, "Inline bitmap request must not include SHM fields")
		}
	case BitmapTransportSHM:
		if !ValidSurfaceID(req.BufferID) || req.Slot < 0 || req.Slot >= BitmapSHMSlots {
			return viewError(CodeInvalidParams, "Invalid SHM bitmap render request bufferId or slot")
		}
	default:
		return viewError(CodeInvalidParams, "Unsupported bitmap transport %q", req.Transport)
	}
	return nil
}

func ValidateBitmapResult(req BitmapRenderRequest, res BitmapRenderResult) error {
	if res.SessionID != req.SessionID || res.ViewID != req.ViewID || res.NodeID != req.NodeID ||
		res.Revision != req.Revision || res.ViewVersion != req.ViewVersion || res.FrameSeq != req.FrameSeq {
		return viewError(CodeStale, "Bitmap render result header mismatch")
	}
	if res.Width <= 0 || res.Height <= 0 || res.Width > MaxBitmapDim || res.Height > MaxBitmapDim ||
		int64(res.Width)*int64(res.Height) > MaxBitmapPixels {
		return viewError(CodeLimit, "Bitmap result dimensions exceed budget")
	}
	if res.Width != req.PixelWidth || res.Height != req.PixelHeight {
		return viewError(CodeValidation, "Bitmap result dimensions %dx%d do not match requested %dx%d", res.Width, res.Height, req.PixelWidth, req.PixelHeight)
	}
	switch res.Transport {
	case BitmapTransportInlinePNG:
		if req.Transport == BitmapTransportSHM {
			return viewError(CodeValidation, "Received inline PNG reply for SHM request")
		}
		if len(res.PNGData) == 0 || len(res.PNGData) > MaxBitmapInlinePNG {
			return viewError(CodeLimit, "Bitmap inline PNG size invalid or exceeds 2 MiB")
		}
		if res.BufferID != "" || res.Slot != 0 || res.ByteLength != 0 {
			return viewError(CodeValidation, "Inline PNG bitmap result must not carry SHM metadata")
		}
	case BitmapTransportSHM:
		if req.Transport != BitmapTransportSHM {
			return viewError(CodeValidation, "Unexpected SHM reply for non-SHM request")
		}
		wantBytes := res.Width * res.Height * 4
		if len(res.PNGData) != 0 || res.BufferID != req.BufferID || res.Slot != req.Slot || res.ByteLength != wantBytes || wantBytes > MaxBitmapFrameBytes {
			return viewError(CodeValidation, "Invalid SHM bitmap render result metadata")
		}
	default:
		return viewError(CodeValidation, "Unsupported bitmap result transport %q", res.Transport)
	}
	return nil
}

// CollectBitmapFrameSeqs returns the frameSeq of every bitmap node in root.
func CollectBitmapFrameSeqs(root *Node) map[string]uint64 {
	var out map[string]uint64
	var walk func(*Node)
	walk = func(n *Node) {
		if n == nil {
			return
		}
		if n.Type == "bitmap" && n.Props.Bitmap != nil {
			if out == nil {
				out = make(map[string]uint64)
			}
			out[n.ID] = n.Props.Bitmap.FrameSeq
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(root)
	return out
}

// CheckBitmapFrameSeqs rejects any bitmap node whose frameSeq regressed below
// the previously observed value in the same view.
func CheckBitmapFrameSeqs(prev map[string]uint64, root *Node) error {
	if len(prev) == 0 {
		return nil
	}
	var walk func(*Node) error
	walk = func(n *Node) error {
		if n == nil {
			return nil
		}
		if n.Type == "bitmap" && n.Props.Bitmap != nil {
			if old, ok := prev[n.ID]; ok && n.Props.Bitmap.FrameSeq < old {
				return viewError(CodeStale, "Bitmap %s frameSeq regressed", n.ID)
			}
		}
		for i := range n.Children {
			if err := walk(&n.Children[i]); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

func (s *editorSession) renderBitmap(ctx context.Context, raw []byte) (BitmapRenderResult, error) {
	if !utf8.Valid(raw) {
		return BitmapRenderResult{}, viewError(CodeInvalidParams, "Invalid bitmap render request")
	}
	req, err := decodeStrictBitmapRequest(raw)
	if err != nil {
		return BitmapRenderResult{}, err
	}
	if err := ValidateBitmapRequest(req); err != nil {
		return BitmapRenderResult{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	provider, shmBuf, done, err := s.beginBitmapRead(ctx, req, cancel)
	if err != nil {
		return BitmapRenderResult{}, err
	}
	defer close(done)

	dst := image.NewRGBA(image.Rect(0, 0, req.PixelWidth, req.PixelHeight))
	meta, err := provider.RenderBitmap(ctx, req, dst)
	if ctx.Err() != nil {
		return BitmapRenderResult{}, ctx.Err()
	}
	if err != nil {
		return BitmapRenderResult{}, err
	}
	w, h := meta.Width, meta.Height
	if w == 0 {
		w = dst.Bounds().Dx()
	}
	if h == 0 {
		h = dst.Bounds().Dy()
	}
	if w != req.PixelWidth || h != req.PixelHeight {
		return BitmapRenderResult{}, viewError(CodeValidation, "BitmapProvider rendered %dx%d, expected %dx%d", w, h, req.PixelWidth, req.PixelHeight)
	}

	var res BitmapRenderResult
	if shmBuf != nil {
		if err := shmBuf.WriteSlot(req.Slot, dst.Pix); err != nil {
			return BitmapRenderResult{}, viewError(CodeUnsupported, "SHM write failed: %v", err)
		}
		res = BitmapRenderResult{
			SessionID:   req.SessionID,
			ViewID:      req.ViewID,
			NodeID:      req.NodeID,
			Revision:    req.Revision,
			ViewVersion: req.ViewVersion,
			FrameSeq:    req.FrameSeq,
			Transport:   BitmapTransportSHM,
			Width:       w,
			Height:      h,
			BufferID:    req.BufferID,
			Slot:        req.Slot,
			ByteLength:  len(dst.Pix),
		}
	} else {
		var buf bytes.Buffer
		bw := &boundedBitmapWriter{ctx: ctx, dst: &buf, limit: MaxBitmapInlinePNG}
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(bw, dst); err != nil {
			if ctx.Err() != nil {
				return BitmapRenderResult{}, ctx.Err()
			}
			if bw.exceeded {
				return BitmapRenderResult{}, viewError(CodeLimit, "Encoded PNG exceeds 2 MiB inline limit")
			}
			return BitmapRenderResult{}, viewError(CodeValidation, "PNG encode failed: %v", err)
		}
		res = BitmapRenderResult{
			SessionID:   req.SessionID,
			ViewID:      req.ViewID,
			NodeID:      req.NodeID,
			Revision:    req.Revision,
			ViewVersion: req.ViewVersion,
			FrameSeq:    req.FrameSeq,
			Transport:   BitmapTransportInlinePNG,
			Width:       w,
			Height:      h,
			PNGData:     buf.Bytes(),
		}
	}
	if err := ValidateBitmapResult(req, res); err != nil {
		return BitmapRenderResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return BitmapRenderResult{}, err
	}
	return res, nil
}

func (s *editorSession) beginBitmapRead(ctx context.Context, req BitmapRenderRequest, cancel context.CancelFunc) (BitmapProvider, *shmClientBuffer, chan struct{}, error) {
	if err := s.enter(ctx); err != nil {
		return nil, nil, nil, err
	}
	defer func() { <-s.gate }()
	if s.closed || s.model == nil {
		return nil, nil, nil, viewError(CodeExpired, "No active document")
	}
	provider, ok := s.model.(BitmapProvider)
	if !slices.Contains(s.renderCaps, CapabilityBitmap) || !ok {
		return nil, nil, nil, viewError(CodeUnsupported, "Bitmap provider not negotiated")
	}
	v, ok := s.views[req.ViewID]
	if !ok {
		return nil, nil, nil, viewError(CodeExpired, "Unknown bitmap view")
	}
	if v.Root == nil || req.Revision != s.state.Revision || req.Revision != v.Revision || req.ViewVersion != v.ViewVersion {
		return nil, nil, nil, viewError(CodeStale, "Stale bitmap request")
	}
	node := findBitmapNode(v.Root, req.NodeID)
	if node == nil || node.Props.Bitmap == nil {
		return nil, nil, nil, viewError(CodeValidation, "Unknown bitmap node %q", req.NodeID)
	}
	if node.Props.Bitmap.FrameSeq != req.FrameSeq {
		return nil, nil, nil, viewError(CodeStale, "Stale bitmap frameSeq")
	}
	var shmBuf *shmClientBuffer
	if req.Transport == BitmapTransportSHM {
		if !slices.Contains(s.renderCaps, CapabilityBitmapSHM) {
			return nil, nil, nil, viewError(CodeUnsupported, "Bitmap SHM not negotiated")
		}
		shmBuf = s.shmBuffers[req.BufferID]
		if shmBuf == nil || shmBuf.viewID != req.ViewID || shmBuf.nodeID != req.NodeID {
			return nil, nil, nil, viewError(CodeExpired, "Unknown or detached SHM buffer %q", req.BufferID)
		}
		if req.Slot < 0 || req.Slot >= shmBuf.slots || req.PixelWidth*req.PixelHeight*4 > shmBuf.slotBytes {
			return nil, nil, nil, viewError(CodeLimit, "Bitmap frame exceeds attached SHM slot size")
		}
	}
	// Max 1 concurrent render per (view, node) so slow frames never pile up.
	done, err := s.admitReadLocked("bitmap", req.ViewID, req.NodeID, 1, true, cancel)
	if err != nil {
		return nil, nil, nil, err
	}
	return provider, shmBuf, done, nil
}

func findBitmapNode(n *Node, id string) *Node {
	if n == nil {
		return nil
	}
	if n.ID == id && n.Type == "bitmap" {
		return n
	}
	for i := range n.Children {
		if got := findBitmapNode(&n.Children[i], id); got != nil {
			return got
		}
	}
	return nil
}

type boundedBitmapWriter struct {
	ctx      context.Context
	dst      *bytes.Buffer
	limit    int
	exceeded bool
}

func (w *boundedBitmapWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.dst.Len()+len(p) > w.limit {
		w.exceeded = true
		return 0, viewError(CodeLimit, "Encoded PNG exceeds 2 MiB inline limit")
	}
	return w.dst.Write(p)
}

func isBitmapOpEvent(typ string) bool {
	return strings.HasPrefix(typ, "bitmap.")
}

// ComputeBitmapPixelSize returns bounded pixel dimensions matching (logicalW, logicalH)
// at the given HiDPI scale while respecting MaxBitmapDim and MaxBitmapPixels.
func ComputeBitmapPixelSize(logicalW, logicalH, scale float32) (int, int) {
	if logicalW < 1 {
		logicalW = 1
	}
	if logicalH < 1 {
		logicalH = 1
	}
	if scale < 0.5 || math.IsNaN(float64(scale)) || math.IsInf(float64(scale), 0) {
		scale = 1
	}
	if scale > 8 {
		scale = 8
	}
	pw := int(math.Round(float64(logicalW * scale)))
	ph := int(math.Round(float64(logicalH * scale)))
	if pw < 1 {
		pw = 1
	}
	if ph < 1 {
		ph = 1
	}
	if pw > MaxBitmapDim {
		ph = max(1, int(math.Round(float64(ph)*float64(MaxBitmapDim)/float64(pw))))
		pw = MaxBitmapDim
	}
	if ph > MaxBitmapDim {
		pw = max(1, int(math.Round(float64(pw)*float64(MaxBitmapDim)/float64(ph))))
		ph = MaxBitmapDim
	}
	if int64(pw)*int64(ph) > MaxBitmapPixels {
		k := math.Sqrt(float64(MaxBitmapPixels) / (float64(pw) * float64(ph)))
		pw = max(1, int(math.Floor(float64(pw)*k)))
		ph = max(1, int(math.Floor(float64(ph)*k)))
	}
	return pw, ph
}
