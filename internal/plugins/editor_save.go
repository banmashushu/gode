package plugins

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	gp "gode/pkg/godeplugin"
)

// Write serializes one revision. committed tracks the host transaction, not
// receipt of finishSave. A lost reply after rename must never repeat a write.
// The caller supplies the only possible sink (original, new copy or backup).
func (s *EditorSession) Write(ctx context.Context, purpose string, commit func([]byte) error) (committed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return false, ErrReloadBusy
	}
	return s.writeLocked(ctx, purpose, commit)
}

func (s *EditorSession) writeLocked(ctx context.Context, purpose string, commit func([]byte) error) (committed bool, err error) {
	if s.readOnly || s.panel {
		return false, &gp.RPCError{Code: gp.CodeForbidden, Message: "read-only editor"}
	}
	outcome := map[string]string{"save": "committed", "copy": "exported", "backup": "backedUp"}[purpose]
	if outcome == "" || commit == nil {
		return false, errors.New("missing editor save destination")
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	s.cancelPageReadsLocked("")
	req := gp.PrepareSaveRequest{SessionID: s.id, SaveID: randomHex(16), Revision: s.state.Revision, Purpose: purpose}
	// A missing size is not an authorization to replace the file with
	// zero bytes. A missing revision is not revision zero either.
	var info struct {
		SaveID, StateID, SHA256 string
		Revision                *uint64
		Size                    *int64
	}
	err = s.call(ctx, gp.MethodSurfacePrepareSave, req, &info)
	var remote *gp.RPCError
	if errors.As(err, &remote) {
		return false, err
	} // explicitly rejected, no output to release
	defer func() {
		finish := gp.FinishSaveRequest{SessionID: s.id, SaveID: req.SaveID, Outcome: "aborted"}
		if committed {
			finish.Outcome, finish.SHA256 = outcome, info.SHA256
		}
		if ackErr := s.finish(finish); ackErr != nil {
			// The SDK may still be frozen. Allow recovery, never replay a
			// transaction which the host already committed.
			s.stopped.Store(true)
			err = errors.Join(err, fmt.Errorf("editor save acknowledgement: %w", ackErr))
		}
	}()
	if err != nil {
		return false, err
	}
	if info.SaveID != req.SaveID || info.Revision == nil || *info.Revision != req.Revision || info.StateID != s.state.StateID ||
		info.Size == nil || *info.Size < 0 || *info.Size > gp.MaxDocumentBytes || len(info.SHA256) != 64 {
		return false, errors.New("invalid editor output metadata")
	}
	size := *info.Size
	data := make([]byte, 0, int(size))
	for {
		offset := int64(len(data))
		part := gp.ReadOutputRequest{SessionID: s.id, SaveID: req.SaveID, Offset: offset, Length: gp.MaxChunkBytes}
		// Decode the wire type explicitly. encoding/json also accepts
		// a numeric array as []byte and silently fills absent fields.
		var chunk struct {
			Offset *int64
			Data   *string
			EOF    *bool
		}
		if err := s.call(ctx, gp.MethodSurfaceReadOutput, part, &chunk); err != nil {
			return false, err
		}
		if chunk.Offset == nil || *chunk.Offset != offset || chunk.Data == nil || chunk.EOF == nil ||
			len(*chunk.Data) > base64.StdEncoding.EncodedLen(part.Length) || strings.ContainsAny(*chunk.Data, "\r\n") {
			return false, errors.New("invalid editor output chunk")
		}
		block, decodeErr := base64.StdEncoding.Strict().DecodeString(*chunk.Data)
		end := offset + int64(len(block))
		if decodeErr != nil || len(block) > part.Length || end > size || *chunk.EOF != (end == size) || !*chunk.EOF && end == offset {
			return false, errors.New("invalid editor output offset, encoding, length or end marker")
		}
		data = append(data, block...)
		if *chunk.EOF {
			break
		}
	}
	if digest(data) != info.SHA256 {
		return false, errors.New("editor output checksum mismatch")
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if !s.Alive() || !s.manager.installationCurrent(s.owner) {
		return false, errInstanceRetired
	}
	if err = commit(data); err != nil {
		return false, err
	}
	if purpose == "save" {
		s.documentEvent("document.saved", "self", req.Revision)
	}
	return true, nil
}

// Only the final acknowledgement is idempotently retried. A canceled Save
// still has to release its frozen snapshot.
func (s *EditorSession) finish(req gp.FinishSaveRequest) error {
	var err error
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
		var res gp.OKResult
		err = s.call(ctx, gp.MethodSurfaceFinishSave, req, &res)
		cancel()
		if err == nil {
			if !res.OK {
				return errors.New("plugin refused editor save outcome")
			}
			return nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			break
		}
	}
	return err
}
