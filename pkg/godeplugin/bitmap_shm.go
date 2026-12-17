package godeplugin

import (
	"context"
	"encoding/json"
	"slices"
	"unicode/utf8"
)

const (
	BitmapTransportSHM = "shm"
	BitmapSHMSlots     = 2
	MaxSHMBuffers      = 8
	MaxSHMPluginBytes  = 64 << 20 // 64 MiB per-session SHM quota
)

const (
	BitmapSHMKindFile  = "file"
	BitmapSHMKindMemfd = "memfd"
	BitmapSHMKindWin32 = "win32-mapping"
)

// BitmapAttachRequest attaches a host-allocated shared-memory double buffer to
// one bitmap node in a session view. The host owns buffer allocation, security
// permissions, slot arbitration, and cleanup.
type BitmapAttachRequest struct {
	SessionID string `json:"sessionId"`
	ViewID    string `json:"viewId"`
	NodeID    string `json:"nodeId"`
	BufferID  string `json:"bufferId"`
	Kind      string `json:"kind"` // "file" | "memfd" | "win32-mapping"
	Path      string `json:"path,omitempty"`
	Handle    uint64 `json:"handle,omitempty"`
	Slots     int    `json:"slots"`
	SlotBytes int    `json:"slotBytes"`
}

type BitmapAttachResult struct {
	OK       bool   `json:"ok"`
	BufferID string `json:"bufferId"`
}

type BitmapDetachRequest struct {
	SessionID string `json:"sessionId"`
	BufferID  string `json:"bufferId"`
}

func ValidateBitmapAttachRequest(req BitmapAttachRequest) error {
	if !ValidSurfaceID(req.SessionID) || !ValidSurfaceID(req.ViewID) || !ValidSurfaceID(req.NodeID) || !ValidSurfaceID(req.BufferID) {
		return viewError(CodeInvalidParams, "Invalid bitmap attach identity")
	}
	if req.Slots != BitmapSHMSlots {
		return viewError(CodeInvalidParams, "Bitmap SHM requires exactly %d slots", BitmapSHMSlots)
	}
	if req.SlotBytes <= 0 || req.SlotBytes > MaxBitmapFrameBytes {
		return viewError(CodeLimit, "Bitmap SHM slot size exceeds 16 MiB")
	}
	switch req.Kind {
	case BitmapSHMKindFile, BitmapSHMKindMemfd:
		if req.Path == "" || len(req.Path) > 4096 || !utf8.ValidString(req.Path) || req.Handle != 0 {
			return viewError(CodeInvalidParams, "Invalid unix bitmap SHM path")
		}
	case BitmapSHMKindWin32:
		if req.Handle == 0 || req.Path != "" {
			return viewError(CodeInvalidParams, "Invalid win32 bitmap SHM handle")
		}
	default:
		return viewError(CodeUnsupported, "Unsupported bitmap SHM kind %q", req.Kind)
	}
	return nil
}

func ValidateBitmapDetachRequest(req BitmapDetachRequest) error {
	if !ValidSurfaceID(req.SessionID) || !ValidSurfaceID(req.BufferID) {
		return viewError(CodeInvalidParams, "Invalid bitmap detach identity")
	}
	return nil
}

func (s *editorSession) attachBitmapSHM(_ context.Context, raw json.RawMessage) (BitmapAttachResult, error) {
	var req BitmapAttachRequest
	if !utf8.Valid(raw) || json.Unmarshal(raw, &req) != nil {
		return BitmapAttachResult{}, viewError(CodeInvalidParams, "Invalid bitmap attach request")
	}
	owned := false
	defer func() {
		if !owned {
			closeRejectedSHMHandle(req)
		}
	}()
	if !slices.Contains(s.renderCaps, CapabilityBitmapSHM) {
		return BitmapAttachResult{}, viewError(CodeUnsupported, "Bitmap SHM capability not negotiated")
	}
	if err := ValidateBitmapAttachRequest(req); err != nil {
		return BitmapAttachResult{}, err
	}
	v, ok := s.views[req.ViewID]
	if !ok || v.Root == nil {
		return BitmapAttachResult{}, viewError(CodeExpired, "Unknown bitmap view")
	}
	if findBitmapNode(v.Root, req.NodeID) == nil {
		return BitmapAttachResult{}, viewError(CodeValidation, "Unknown bitmap node %q", req.NodeID)
	}
	if s.shmBuffers == nil {
		s.shmBuffers = make(map[string]*shmClientBuffer)
	}
	if _, dup := s.shmBuffers[req.BufferID]; dup {
		return BitmapAttachResult{}, viewError(CodeConflict, "Duplicate bitmap SHM bufferId")
	}
	if len(s.shmBuffers) >= MaxSHMBuffers {
		return BitmapAttachResult{}, viewError(CodeLimit, "Too many attached SHM buffers")
	}
	var totalBytes int64
	for _, b := range s.shmBuffers {
		totalBytes += int64(b.slots) * int64(b.slotBytes)
	}
	addBytes := int64(req.Slots) * int64(req.SlotBytes)
	if totalBytes+addBytes > MaxSHMPluginBytes {
		return BitmapAttachResult{}, viewError(CodeLimit, "Session SHM quota exceeded")
	}
	buf, err := openSHMClientBuffer(req)
	if err != nil {
		return BitmapAttachResult{}, viewError(CodeUnsupported, "Unable to open bitmap SHM buffer: %v", err)
	}
	owned = true
	s.shmBuffers[req.BufferID] = buf
	return BitmapAttachResult{OK: true, BufferID: req.BufferID}, nil
}

func (s *editorSession) detachBitmapSHM(ctx context.Context, raw json.RawMessage) (OKResult, error) {
	var req BitmapDetachRequest
	if !utf8.Valid(raw) || json.Unmarshal(raw, &req) != nil {
		return OKResult{}, viewError(CodeInvalidParams, "Invalid bitmap detach request")
	}
	if err := ValidateBitmapDetachRequest(req); err != nil {
		return OKResult{}, err
	}
	if buf, ok := s.shmBuffers[req.BufferID]; ok {
		// Cancel and drain only reads belonging to this buffer's (viewID, nodeID) (M5).
		if err := s.waitNodeReads(ctx, "bitmap", buf.viewID, buf.nodeID); err != nil {
			return OKResult{}, err
		}
		buf.Close()
		delete(s.shmBuffers, req.BufferID)
	}
	return OKResult{OK: true}, nil
}

func (s *editorSession) detachViewSHMBuffers(viewID string) {
	for id, buf := range s.shmBuffers {
		if viewID == "" || buf.viewID == viewID {
			buf.Close()
			delete(s.shmBuffers, id)
		}
	}
}
