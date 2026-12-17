package plugins

import (
	"context"
	"errors"
	"image"
	"slices"
	"sync"
	"time"

	gp "gode/pkg/godeplugin"
)

type shmSlotState uint8

const (
	shmSlotFree shmSlotState = iota
	shmSlotWriting
	shmSlotReady
	shmSlotReading
)

type shmBufferKey struct {
	viewID string
	nodeID string
}

type hostSHMBuffer struct {
	mu            sync.Mutex
	drained       *sync.Cond
	bufferID      string
	viewID        string
	nodeID        string
	slotBytes     int
	slots         [gp.BitmapSHMSlots]shmSlotState
	nextSlot      int
	activeReaders int
	plat          *platformSHM
	closing       bool
	closed        bool
}

func newHostSHMBuffer(bufferID, viewID, nodeID string, slotBytes int, plat *platformSHM) *hostSHMBuffer {
	b := &hostSHMBuffer{
		bufferID:  bufferID,
		viewID:    viewID,
		nodeID:    nodeID,
		slotBytes: slotBytes,
		plat:      plat,
	}
	b.drained = sync.NewCond(&b.mu)
	return b
}

func (b *hostSHMBuffer) acquireWriteSlot() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closing || b.closed || b.plat == nil {
		return -1, errors.New("shm buffer closed")
	}
	for i := 0; i < gp.BitmapSHMSlots; i++ {
		idx := (b.nextSlot + i) % gp.BitmapSHMSlots
		if b.slots[idx] == shmSlotFree {
			b.slots[idx] = shmSlotWriting
			b.nextSlot = (idx + 1) % gp.BitmapSHMSlots
			return idx, nil
		}
	}
	return -1, &gp.RPCError{Code: gp.CodeBusy, Message: "All bitmap SHM slots busy"}
}

// markReadyAndRead pins b.activeReaders across the entire snapshot copy so
// concurrent close() cannot UnmapViewOfFile or close the backing fd mid-read (B2).
func (b *hostSHMBuffer) markReadyAndRead(slot int, w, h int) (*image.RGBA, error) {
	b.mu.Lock()
	if b.closing || b.closed || b.plat == nil || slot < 0 || slot >= gp.BitmapSHMSlots || b.slots[slot] != shmSlotWriting {
		if slot >= 0 && slot < gp.BitmapSHMSlots && b.slots[slot] == shmSlotWriting {
			b.slots[slot] = shmSlotFree
		}
		b.mu.Unlock()
		return nil, errors.New("invalid or closing shm buffer for read")
	}
	b.slots[slot] = shmSlotReady
	b.slots[slot] = shmSlotReading
	b.activeReaders++
	plat := b.plat
	slotBytes := b.slotBytes
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		if slot >= 0 && slot < gp.BitmapSHMSlots && b.slots[slot] == shmSlotReading {
			b.slots[slot] = shmSlotFree
		}
		b.activeReaders--
		if b.activeReaders == 0 && b.drained != nil {
			b.drained.Broadcast()
		}
		b.mu.Unlock()
	}()

	need := w * h * 4
	if need <= 0 || need > slotBytes || need > gp.MaxBitmapFrameBytes {
		return nil, &gp.RPCError{Code: gp.CodeLimit, Message: "Bitmap SHM frame exceeds slot size"}
	}
	// Always allocate a fresh immutable *image.RGBA snapshot so MyGo Bitmap.Update
	// never aliases mutable SHM memory.
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	off := int64(slot) * int64(slotBytes)
	if err := plat.readAt(rgba.Pix, off); err != nil {
		return nil, err
	}
	return rgba, nil
}

func (b *hostSHMBuffer) releaseWriteSlot(slot int) {
	b.mu.Lock()
	if slot >= 0 && slot < gp.BitmapSHMSlots && b.slots[slot] == shmSlotWriting {
		b.slots[slot] = shmSlotFree
	}
	b.mu.Unlock()
}

// close marks the buffer closing, waits for any pinned reader to finish copying
// its immutable RGBA snapshot, and only then releases OS mappings/fds (B2).
func (b *hostSHMBuffer) close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closing = true
	for b.activeReaders > 0 && b.drained != nil {
		b.drained.Wait()
	}
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	plat := b.plat
	b.plat = nil
	b.mu.Unlock()
	if plat != nil {
		plat.close()
	}
}

func roundSHMSlotBytes(need int) int {
	const quantum = 256 << 10 // 256 KiB alignment
	rounded := ((need + quantum - 1) / quantum) * quantum
	if rounded < quantum {
		rounded = quantum
	}
	if rounded > gp.MaxBitmapFrameBytes {
		return gp.MaxBitmapFrameBytes
	}
	return rounded
}

func (s *EditorSession) hasBitmapSHM() bool {
	return slices.Contains(s.renderCaps, gp.CapabilityBitmapSHM) && s.cmd != nil && s.cmd.Process != nil
}

func (s *EditorSession) ensureSHMBuffer(ctx context.Context, viewID, nodeID string, needBytes int) (*hostSHMBuffer, error) {
	if !s.hasBitmapSHM() {
		return nil, &gp.RPCError{Code: gp.CodeUnsupported, Message: "Bitmap SHM unavailable"}
	}
	if needBytes <= 0 || needBytes > gp.MaxBitmapFrameBytes {
		return nil, &gp.RPCError{Code: gp.CodeLimit, Message: "Frame exceeds 16 MiB SHM limit"}
	}
	key := shmBufferKey{viewID: viewID, nodeID: nodeID}
	slotBytes := roundSHMSlotBytes(needBytes)
	totalBytes := int64(gp.BitmapSHMSlots) * int64(slotBytes)

	s.mu.Lock()
	if s.closed || s.stopped.Load() || s.frozen.Load() {
		s.mu.Unlock()
		return nil, ErrReloadBusy
	}
	if view, ok := s.views[viewID]; !ok || view.Root == nil || findNodeByIDAndType(view.Root, nodeID, "bitmap") == nil {
		s.mu.Unlock()
		return nil, &gp.RPCError{Code: gp.CodeStale, Message: "Bitmap view or node unavailable"}
	}
	if existing := s.shmBuffers[key]; existing != nil && !existing.closing && !existing.closed && existing.slotBytes >= needBytes {
		s.mu.Unlock()
		return existing, nil
	}
	// Serialize per-(view,node) attach/replacement so concurrent callers cannot
	// double-allocate or detach an active buffer (H3).
	if s.attachingSHM[key] {
		s.mu.Unlock()
		return nil, &gp.RPCError{Code: gp.CodeBusy, Message: "Bitmap SHM attach already in progress"}
	}
	old := s.shmBuffers[key]
	if old != nil {
		delete(s.shmBuffers, key)
	}
	var usedBytes int64
	for _, b := range s.shmBuffers {
		usedBytes += int64(gp.BitmapSHMSlots) * int64(b.slotBytes)
	}
	if len(s.shmBuffers)+s.pendingSHMCount >= gp.MaxSHMBuffers ||
		usedBytes+s.pendingSHMBytes+totalBytes > gp.MaxSHMPluginBytes {
		s.mu.Unlock()
		if old != nil {
			s.detachAndCloseSHM(old)
		}
		return nil, &gp.RPCError{Code: gp.CodeLimit, Message: "Per-session bitmap SHM quota exceeded"}
	}
	if s.attachingSHM == nil {
		s.attachingSHM = make(map[shmBufferKey]bool)
	}
	s.attachingSHM[key] = true
	s.pendingSHMBytes += totalBytes
	s.pendingSHMCount++
	s.mu.Unlock()

	releaseReservation := func() {
		s.mu.Lock()
		delete(s.attachingSHM, key)
		s.pendingSHMBytes -= totalBytes
		s.pendingSHMCount--
		s.mu.Unlock()
	}

	if old != nil {
		s.detachAndCloseSHM(old)
	}

	bufID := "shm-" + randomHex(12)
	plat, err := allocatePlatformSHM(bufID, totalBytes, s.cmd.Process.Pid)
	if err != nil {
		releaseReservation()
		return nil, err
	}
	attachReq := gp.BitmapAttachRequest{
		SessionID: s.id,
		ViewID:    viewID,
		NodeID:    nodeID,
		BufferID:  bufID,
		Slots:     gp.BitmapSHMSlots,
		SlotBytes: slotBytes,
	}
	plat.attachParams(&attachReq)
	var attachRes gp.BitmapAttachResult
	attachCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err = s.call(attachCtx, gp.MethodSurfaceBitmapAttach, attachReq, &attachRes)
	cancel()
	if err != nil || !attachRes.OK || attachRes.BufferID != bufID {
		// If the acknowledgement was lost/ambiguous (non-RPCError), send an
		// idempotent detach so the plugin does not retain an orphaned buffer (H4).
		var rpc *gp.RPCError
		if err != nil && !errors.As(err, &rpc) && s.Alive() {
			dctx, dcancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			var ok gp.OKResult
			_ = s.call(dctx, gp.MethodSurfaceBitmapDetach, gp.BitmapDetachRequest{SessionID: s.id, BufferID: bufID}, &ok)
			dcancel()
		}
		plat.close()
		releaseReservation()
		if err == nil {
			err = errors.New("plugin rejected bitmap SHM attach")
		}
		return nil, err
	}

	buf := newHostSHMBuffer(bufID, viewID, nodeID, slotBytes, plat)
	s.mu.Lock()
	delete(s.attachingSHM, key)
	s.pendingSHMBytes -= totalBytes
	s.pendingSHMCount--
	if s.closed || s.stopped.Load() || s.frozen.Load() || s.views[viewID].Root == nil || findNodeByIDAndType(s.views[viewID].Root, nodeID, "bitmap") == nil {
		s.mu.Unlock()
		s.detachAndCloseSHM(buf)
		return nil, &gp.RPCError{Code: gp.CodeStale, Message: "View or node closed during SHM attach"}
	}
	if s.shmBuffers == nil {
		s.shmBuffers = make(map[shmBufferKey]*hostSHMBuffer)
	}
	s.shmBuffers[key] = buf
	s.mu.Unlock()
	return buf, nil
}

func (s *EditorSession) retireSHMBuffer(key shmBufferKey, target *hostSHMBuffer) {
	if target == nil {
		return
	}
	s.mu.Lock()
	if cur := s.shmBuffers[key]; cur == target {
		delete(s.shmBuffers, key)
	}
	s.mu.Unlock()
	s.detachAndCloseSHM(target)
}

func (s *EditorSession) detachAndCloseSHM(buf *hostSHMBuffer) {
	if buf == nil {
		return
	}
	if s.Alive() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		var ok gp.OKResult
		_ = s.call(ctx, gp.MethodSurfaceBitmapDetach, gp.BitmapDetachRequest{
			SessionID: s.id,
			BufferID:  buf.bufferID,
		}, &ok)
		cancel()
	}
	buf.close()
}

// reconcileViewSHMBuffers detaches and closes any SHM buffers belonging to
// bitmap nodes that were removed in the newly accepted view (H5).
func (s *EditorSession) reconcileViewSHMBuffers(viewID string, root *gp.Node) {
	s.mu.Lock()
	var victims []*hostSHMBuffer
	for k, b := range s.shmBuffers {
		if k.viewID == viewID && findNodeByIDAndType(root, k.nodeID, "bitmap") == nil {
			victims = append(victims, b)
			delete(s.shmBuffers, k)
		}
	}
	s.mu.Unlock()
	for _, b := range victims {
		s.detachAndCloseSHM(b)
	}
}

func (s *EditorSession) closeSHMBuffersForView(viewID string, notifyPlugin bool) {
	s.mu.Lock()
	var victims []*hostSHMBuffer
	for k, b := range s.shmBuffers {
		if viewID == "" || k.viewID == viewID {
			victims = append(victims, b)
			delete(s.shmBuffers, k)
		}
	}
	s.mu.Unlock()
	for _, b := range victims {
		if notifyPlugin {
			s.detachAndCloseSHM(b)
		} else {
			b.close()
		}
	}
}
