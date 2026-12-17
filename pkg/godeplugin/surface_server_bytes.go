package godeplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Only the ReaderAt surface is exposed to the model, never the underlying
// file or the writer used to receive the snapshot.
type verifiedSnapshot struct {
	io.ReaderAt
	size   int64
	digest string
}

func (s verifiedSnapshot) Size() int64    { return s.size }
func (s verifiedSnapshot) SHA256() string { return s.digest }

func newEditorBytes() (*editorBytes, error) {
	f, err := os.CreateTemp("", "gode-editor-*")
	if err != nil {
		return nil, err
	}
	// Unlink immediately where supported so a crashed plugin cannot leave
	// document bytes behind. Windows may require closing the handle first.
	removeOnClose := os.Remove(f.Name()) != nil
	return &editorBytes{file: f, hash: sha256.New(), removeOnClose: removeOnClose}, nil
}

// Record the first error even when the provider ignores a short write.
// Serialize must never accidentally yield a successful truncated output.
func (b *editorBytes) Write(data []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if int64(len(data)) > MaxDocumentBytes-b.size {
		b.err = viewError(CodeLimit, "Editor output exceeds document limit")
		return 0, b.err
	}
	n, err := b.file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	b.err = err
	b.size += int64(n)
	b.hash.Write(data[:n])
	return n, err
}

func (b *editorBytes) digest() string { return hex.EncodeToString(b.hash.Sum(nil)) }

func (b *editorBytes) discard() {
	if b == nil {
		return
	}
	_ = b.file.Close()
	if b.removeOnClose {
		_ = os.Remove(b.file.Name())
	}
}

func (r *editorRegistry) open(ctx context.Context, req OpenRequest) (OpenResult, error) {
	s, err := r.reserve(req)
	if err != nil {
		return OpenResult{}, err
	}
	if req.Mode != "panel" {
		return OpenResult{Status: "loading"}, nil
	}
	// A panel starts without creating a disk-backed file. The reservation
	// holds its gate, not the registry lock, while plugin code is running.
	defer func() { <-s.gate }()
	model, initial, err := s.provider.Open(ctx, s.effectiveOpenRequest(), nil)
	s.model = model
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && (model == nil || initial.Revision != 0 || !ValidSurfaceID(initial.StateID) || initial.CanUndo || initial.CanRedo) {
		err = viewError(CodeValidation, "Invalid initial panel state")
	}
	if err != nil {
		_ = r.release(ctx, s)
		return OpenResult{}, err
	}
	s.initial = initial
	s.statusMu.Lock()
	s.state = initial
	s.statusMu.Unlock()
	return OpenResult{Status: "ready", State: &initial}, nil
}

func validateSnapshot(req OpenRequest) error {
	src := req.Source
	if req.Mode != "edit" && req.Mode != "read" || src == nil || src.Kind != "text" && src.Kind != "bytes" {
		return viewError(CodeUnsupported, "Unsupported mode or source")
	}
	if !ValidSurfaceID(src.DocumentID) || !ValidSurfaceID(src.Name) || strings.ContainsAny(src.Name, `/\`) || src.Name == "." || src.Name == ".." ||
		src.Size < 0 || !validDigest(src.SHA256) {
		return viewError(CodeInvalidParams, "Invalid snapshot metadata")
	}
	if src.Size > MaxDocumentBytes {
		return viewError(CodeLimit, "Document too large")
	}
	return nil
}

func (r *editorRegistry) reserve(req OpenRequest) (*editorSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.providers[req.ProviderID]
	if !ok {
		return nil, viewError(CodeUnsupported, "Unknown provider %q", req.ProviderID)
	}
	panel := req.Mode == "panel"
	kind := CapabilityEditor
	if panel {
		kind = CapabilityPanel
	}
	native := req.Renderer == "native" && p.options.Native && slices.Contains(r.caps, CapabilityNative)
	web := req.Renderer == "webview" && p.options.WebView && slices.Contains(r.caps, CapabilityWebView)
	if !native && !web || panel != p.options.Panel || panel && req.Source != nil || !slices.Contains(r.caps, kind) {
		return nil, viewError(CodeUnsupported, "Unsupported provider, renderer or source")
	}
	if r.sessions[req.SessionID] != nil || slices.Contains(r.released, req.SessionID) {
		return nil, viewError(CodeExpired, "Editor session ID already used")
	}
	if len(r.sessions) >= 64 {
		return nil, viewError(CodeLimit, "Too many editor sessions")
	}
	renderCaps, err := sessionRenderCaps(native, p.options, r.caps, req.RenderCapabilities)
	if err != nil {
		return nil, err
	}
	var data *editorBytes
	if !panel {
		if err := validateSnapshot(req); err != nil {
			return nil, err
		}
		data, err = newEditorBytes()
		if err != nil {
			return nil, err
		}
	}
	if r.sessions == nil {
		r.sessions = make(map[string]*editorSession)
	}
	s := &editorSession{
		open: req, provider: p.provider, grid: slices.Contains(renderCaps, CapabilityGrid), source: data, caps: r.caps, renderCaps: renderCaps,
		gate: make(chan struct{}, 1), views: make(map[string]ViewResult),
	}
	if panel {
		s.gate <- struct{}{}
	}
	r.sessions[req.SessionID] = s
	return s, nil
}

// effectiveOpenRequest returns a copy of the session's OpenRequest whose
// RenderCapabilities reflects the exact authorized subset (never raw input).
func (s *editorSession) effectiveOpenRequest() OpenRequest {
	req := s.open
	if len(s.renderCaps) > 0 {
		list := CapabilityList(slices.Clone(s.renderCaps))
		req.RenderCapabilities = &list
	} else {
		req.RenderCapabilities = nil
	}
	return req
}

// sessionRenderCaps computes the narrowest set of native rendering capabilities
// permitted for a single session: negotiated process caps ∩ provider options ∩
// optional host-selected RenderCapabilities (from surface/open).
func sessionRenderCaps(native bool, opt SurfaceOptions, negotiated []string, requested *CapabilityList) ([]string, error) {
	if !native {
		if requested != nil && len(*requested) > 0 {
			return nil, viewError(CodeUnsupported, "Native renderCapabilities invalid for non-native renderer")
		}
		return nil, nil
	}
	allowed := []string{CapabilityNative}
	if opt.Grid && slices.Contains(negotiated, CapabilityGrid) {
		allowed = append(allowed, CapabilityGrid)
	}
	if slices.Contains(negotiated, CapabilityProviders) {
		if opt.Widgets && slices.Contains(negotiated, CapabilityWidgets) {
			allowed = append(allowed, CapabilityWidgets)
		}
		if opt.Canvas && slices.Contains(negotiated, CapabilityCanvas) {
			allowed = append(allowed, CapabilityCanvas)
		}
		if opt.Bitmap && slices.Contains(negotiated, CapabilityBitmap) {
			allowed = append(allowed, CapabilityBitmap)
			if opt.BitmapSHM && slices.Contains(negotiated, CapabilityBitmapSHM) {
				allowed = append(allowed, CapabilityBitmapSHM)
			}
		}
	}
	if requested != nil {
		narrowed := make([]string, 0, len(allowed))
		for _, c := range allowed {
			if slices.Contains(*requested, c) {
				narrowed = append(narrowed, c)
			}
		}
		if !slices.Contains(narrowed, CapabilityNative) {
			return nil, viewError(CodeUnsupported, "Native renderer requires ui.native/1 in renderCapabilities")
		}
		// Enforce SHM => Bitmap => Native even after host narrowing (M1).
		if !slices.Contains(narrowed, CapabilityBitmap) {
			narrowed = slices.DeleteFunc(narrowed, func(c string) bool { return c == CapabilityBitmapSHM })
		}
		allowed = narrowed
	}
	slices.Sort(allowed)
	return slices.Compact(allowed), nil
}

func validDigest(digest string) bool {
	if len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// The usual JSON decoder also accepts a number array for []byte. Require
// an actual Base64 string, including "" for the final empty-file chunk.
type encodedChunk struct {
	Offset *int64  `json:"offset"`
	Data   *string `json:"data"`
	Last   *bool   `json:"last"`
}

func (s *editorSession) load(ctx context.Context, chunk encodedChunk) (LoadResult, error) {
	b := s.source
	src := s.open.Source
	if chunk.Offset == nil || chunk.Data == nil || chunk.Last == nil {
		return LoadResult{}, viewError(CodeInvalidParams, "Missing snapshot chunk fields")
	}
	if len(*chunk.Data) > base64.StdEncoding.EncodedLen(MaxChunkBytes) {
		return LoadResult{}, viewError(CodeLimit, "Snapshot chunk exceeds limit")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(*chunk.Data)
	if err != nil || strings.ContainsAny(*chunk.Data, "\r\n") {
		return LoadResult{}, viewError(CodeInvalidParams, "Invalid snapshot encoding")
	}
	req := LoadRequest{Offset: *chunk.Offset, Last: *chunk.Last, Data: data}
	if len(req.Data) > MaxChunkBytes {
		return LoadResult{}, viewError(CodeLimit, "Snapshot chunk exceeds limit")
	}
	if req.Offset < 0 || req.Offset > b.size || req.Data == nil || len(req.Data) == 0 && src.Size != 0 {
		return LoadResult{}, viewError(CodeValidation, "Invalid snapshot offset or data")
	}
	next := req.Offset + int64(len(req.Data))
	if next > src.Size || req.Last != (next == src.Size) {
		return LoadResult{}, viewError(CodeValidation, "Incorrect final snapshot length")
	}
	result := LoadResult{NextOffset: next, Status: "loading"}
	part := sourceRange{req.Offset, next}
	if req.Offset < b.size || s.model != nil {
		// Acknowledgments can be retried, including the final chunk after
		// Open. Read back the exact bytes rather than retaining another copy.
		if !slices.Contains(s.received, part) {
			return LoadResult{}, viewError(CodeValidation, "Unknown snapshot chunk boundary")
		}
		prev := make([]byte, len(req.Data))
		if _, err := b.file.ReadAt(prev, req.Offset); err != nil || !bytes.Equal(prev, req.Data) {
			return LoadResult{}, viewError(CodeValidation, "Snapshot retry differs from original chunk")
		}
		if req.Last {
			result.Status, result.State = "ready", s.initial
		}
		return result, nil
	}
	if _, err := b.Write(req.Data); err != nil {
		return LoadResult{}, err
	}
	s.received = appendRecent(s.received, part)
	if !req.Last {
		return result, nil
	}
	if b.digest() != src.SHA256 {
		return LoadResult{}, viewError(CodeValidation, "Snapshot digest mismatch")
	}
	if err := ctx.Err(); err != nil {
		return LoadResult{}, err
	}

	open := s.effectiveOpenRequest()
	metadata := *src
	open.Source = &metadata
	model, state, err := s.provider.Open(ctx, open, verifiedSnapshot{b.file, b.size, src.SHA256})
	s.model = model
	if err != nil {
		return LoadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return LoadResult{}, err
	}
	if model == nil || state.Revision != 0 || !ValidSurfaceID(state.StateID) {
		return LoadResult{}, viewError(CodeValidation, "Invalid initial editor state")
	}
	if _, ok := model.(FileWriter); !ok && open.Mode == "edit" {
		return LoadResult{}, viewError(CodeUnsupported, "Writable editor must implement FileWriter")
	}
	s.initial = state
	s.statusMu.Lock()
	s.state = state
	s.statusMu.Unlock()
	result.Status, result.State = "ready", state
	return result, nil
}

func (s *editorSession) prepareSave(ctx context.Context, req PrepareSaveRequest) (PrepareSaveResult, error) {
	if s.open.Mode != "edit" {
		return PrepareSaveResult{}, viewError(CodeForbidden, "Read-only editor")
	}
	if !ValidSurfaceID(req.SaveID) || req.Purpose != "save" && req.Purpose != "copy" && req.Purpose != "backup" {
		return PrepareSaveResult{}, viewError(CodeInvalidParams, "Invalid save ID or purpose")
	}
	if s.output != nil {
		if s.output.request == req {
			return s.output.info, nil
		}
		return PrepareSaveResult{}, viewError(CodeConflict, "Another output is frozen")
	}
	for _, done := range s.finished {
		if done.SaveID == req.SaveID {
			return PrepareSaveResult{}, viewError(CodeExpired, "Save transaction already finished")
		}
	}
	if s.state.Revision != req.Revision {
		return PrepareSaveResult{}, viewError(CodeStale, "Stale save revision")
	}
	b, err := newEditorBytes()
	if err != nil {
		return PrepareSaveResult{}, err
	}
	writer := s.model.(FileWriter)
	err = writer.Serialize(ctx, req.Revision, b)
	if b.err != nil {
		err = b.err
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		b.discard()
		return PrepareSaveResult{}, err
	}
	info := PrepareSaveResult{SaveID: req.SaveID, StateID: s.state.StateID, Revision: req.Revision, SHA256: b.digest(), Size: b.size}
	s.output = &saveOutput{request: req, info: info, data: b}
	return info, nil
}

func (s *editorSession) readOutput(_ context.Context, req ReadOutputRequest) (ReadOutputResult, error) {
	o := s.output
	if o == nil || req.SaveID != o.info.SaveID {
		return ReadOutputResult{}, viewError(CodeExpired, "No such frozen output")
	}
	if req.Length > MaxChunkBytes {
		return ReadOutputResult{}, viewError(CodeLimit, "Output chunk exceeds limit")
	}
	if req.Offset < 0 || req.Offset > o.info.Size || req.Length < 0 || req.Length == 0 && req.Offset != o.info.Size {
		return ReadOutputResult{}, viewError(CodeInvalidParams, "Invalid output range")
	}
	n := min(int64(req.Length), o.info.Size-req.Offset)
	data := make([]byte, n)
	if _, err := o.data.file.ReadAt(data, req.Offset); err != nil {
		return ReadOutputResult{}, fmt.Errorf("read output: %w", err)
	}
	return ReadOutputResult{Data: data, Offset: req.Offset, EOF: req.Offset+n == o.info.Size}, nil
}

func (s *editorSession) finishSave(_ context.Context, req FinishSaveRequest) (OKResult, error) {
	for _, done := range s.finished {
		if done.SaveID == req.SaveID {
			if done.Outcome == req.Outcome && (req.SHA256 == "" || req.SHA256 == done.SHA256) {
				return OKResult{OK: true}, nil
			}
			return OKResult{}, viewError(CodeConflict, "Conflicting save conclusions")
		}
	}
	o := s.output
	if o == nil || req.SaveID != o.info.SaveID {
		return OKResult{}, viewError(CodeExpired, "No such save transaction")
	}
	want := map[string]string{"save": "committed", "copy": "exported", "backup": "backedUp"}[o.request.Purpose]
	if req.Outcome != "aborted" && (req.Outcome != want || req.SHA256 != "" && req.SHA256 != o.info.SHA256) {
		return OKResult{}, viewError(CodeValidation, "Save outcome or digest mismatch")
	}
	if req.Outcome != "aborted" {
		req.SHA256 = o.info.SHA256
	}
	o.data.discard()
	s.output = nil
	s.finished = appendRecent(s.finished, req)
	return OKResult{OK: true}, nil
}
