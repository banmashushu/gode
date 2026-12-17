package plugins

import (
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	gp "gode/pkg/godeplugin"
)

func TestHostSHMBufferSlotStateMachineAndTruncationSafety(t *testing.T) {
	slotBytes := 16 * 16 * 4
	totalBytes := int64(slotBytes * gp.BitmapSHMSlots)
	plat, err := allocatePlatformSHM("test-shm-1", totalBytes, os.Getpid())
	if err != nil {
		t.Fatalf("allocatePlatformSHM: %v", err)
	}
	var attachReq gp.BitmapAttachRequest
	plat.attachParams(&attachReq)
	if attachReq.Kind == "" {
		t.Fatal("expected non-empty SHM kind")
	}

	buf := newHostSHMBuffer("test-shm-1", "main", "bm", slotBytes, plat)

	// Acquire both double-buffer slots; 3rd concurrent acquire must return CodeBusy.
	s0, err := buf.acquireWriteSlot()
	if err != nil {
		t.Fatalf("acquire slot 0: %v", err)
	}
	s1, err := buf.acquireWriteSlot()
	if err != nil || s1 == s0 {
		t.Fatalf("acquire slot 1: s0=%d s1=%d err=%v", s0, s1, err)
	}
	var rpcErr *gp.RPCError
	if _, err := buf.acquireWriteSlot(); !errors.As(err, &rpcErr) || rpcErr.Code != gp.CodeBusy {
		t.Fatalf("expected CodeBusy when both slots active, got %v", err)
	}

	// Write test pattern to slot 0 directly and read back via markReadyAndRead.
	if attachReq.Path != "" {
		f, err := os.OpenFile(attachReq.Path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open backing path: %v", err)
		}
		payload := make([]byte, slotBytes)
		payload[0], payload[1], payload[2], payload[3] = 11, 22, 33, 255
		if _, err := f.WriteAt(payload, int64(s0)*int64(slotBytes)); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
	}

	rgba, err := buf.markReadyAndRead(s0, 16, 16)
	if err != nil {
		t.Fatalf("markReadyAndRead: %v", err)
	}
	if attachReq.Path != "" && (rgba.Pix[0] != 11 || rgba.Pix[1] != 22 || rgba.Pix[2] != 33 || rgba.Pix[3] != 255) {
		t.Fatalf("unexpected pixel read from SHM: %v", rgba.Pix[:4])
	}

	// Slot s0 must now be free again; release s1 too.
	buf.releaseWriteSlot(s1)

	// Verify truncation safety on file-backed SHM: truncating backing file must
	// return an EOF error safely (NEVER SIGBUS!).
	if attachReq.Kind == gp.BitmapSHMKindFile && attachReq.Path != "" {
		s2, err := buf.acquireWriteSlot()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(attachReq.Path, 8); err != nil {
			t.Fatal(err)
		}
		if _, err := buf.markReadyAndRead(s2, 16, 16); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected EOF on truncated backing file, got %v", err)
		}
	}

	// Close must clean up backing file & directory with zero leaks.
	buf.close()
	if attachReq.Kind == gp.BitmapSHMKindFile && attachReq.Path != "" {
		if _, err := os.Stat(attachReq.Path); !os.IsNotExist(err) {
			t.Fatalf("expected SHM backing file removed after close, stat err=%v", err)
		}
	}
}

func TestComputeSessionRenderCapsIncludesOptionalBitmapSHM(t *testing.T) {
	providerCaps := []string{gp.CapabilityNative, gp.CapabilityBitmap, gp.CapabilityBitmapSHM}
	// Renderer only declares ui.bitmap/1 -> still receives optional ui.bitmap.shm/1 acceleration.
	got := computeSessionRenderCaps(providerCaps, []string{gp.CapabilityBitmap})
	if !slices.Contains(got, gp.CapabilityBitmap) || !slices.Contains(got, gp.CapabilityBitmapSHM) {
		t.Fatalf("expected optional ui.bitmap.shm/1 enabled alongside ui.bitmap/1, got %v", got)
	}
	// Sibling renderer without ui.bitmap/1 must NEVER receive ui.bitmap.shm/1.
	plain := computeSessionRenderCaps(providerCaps, nil)
	if slices.Contains(plain, gp.CapabilityBitmapSHM) || slices.Contains(plain, gp.CapabilityBitmap) {
		t.Fatalf("plain renderer leaked bitmap/SHM caps: %v", plain)
	}
}
