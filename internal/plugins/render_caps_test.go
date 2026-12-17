package plugins

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	gp "gode/pkg/godeplugin"
)

func TestComputeSessionRenderCapsAndMethodSizeLimits(t *testing.T) {
	got := computeSessionRenderCaps(
		[]string{gp.CapabilityNative, gp.CapabilityGrid, gp.CapabilityCanvas, gp.CapabilityBitmap},
		[]string{gp.CapabilityCanvas},
	)
	want := []string{gp.CapabilityCanvas, gp.CapabilityNative}
	if !slices.Equal(got, want) {
		t.Fatalf("computeSessionRenderCaps = %v, want %v", got, want)
	}

	// 2.5 MiB canvas and bitmap responses are accepted (up to 4 MiB), while
	// regular view replies above 1 MiB are rejected.
	big := json.RawMessage(`{"x":"` + string(bytes.Repeat([]byte("a"), 2<<20)) + `"}`)
	if err := validateEditorReply(gp.MethodSurfaceCanvas, big); err != nil {
		t.Fatalf("2 MiB canvas reply rejected: %v", err)
	}
	if err := validateEditorReply(gp.MethodSurfaceBitmapRender, big); err != nil {
		t.Fatalf("2 MiB bitmap reply rejected: %v", err)
	}
	if err := validateEditorReply(gp.MethodSurfaceView, big); err == nil {
		t.Fatal("2 MiB view reply should be rejected")
	}

	tooBig := json.RawMessage(`{"x":"` + string(bytes.Repeat([]byte("a"), 4<<20+10)) + `"}`)
	if err := validateEditorReply(gp.MethodSurfaceCanvas, tooBig); err == nil {
		t.Fatal(">4 MiB canvas reply should be rejected")
	}
	if err := validateEditorReply(gp.MethodSurfaceBitmapRender, tooBig); err == nil {
		t.Fatal(">4 MiB bitmap reply should be rejected")
	}
}
