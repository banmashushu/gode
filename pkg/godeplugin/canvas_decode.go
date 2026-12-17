package godeplugin

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"unicode/utf8"
)

// DecodeCanvasScene strictly decodes and validates a surface/canvas reply using
// bounded streaming JSON decoding so malformed payloads cannot trigger unbounded
// allocations before limit checks run.
func DecodeCanvasScene(req CanvasRequest, raw json.RawMessage) (CanvasScene, error) {
	var scene CanvasScene
	if err := scene.UnmarshalJSON(raw); err != nil {
		return CanvasScene{}, err
	}
	if err := ValidateCanvasScene(req, scene); err != nil {
		return CanvasScene{}, err
	}
	return scene, nil
}

// UnmarshalJSON enforces the 4 MiB byte cap, UTF-8 validity, exact field names
// (no duplicates, case aliases, or unknown keys), required header/item fields,
// and streaming array bounds before allocating nested slices.
func (s *CanvasScene) UnmarshalJSON(data []byte) error {
	if len(data) > MaxCanvasBytes {
		return viewError(CodeLimit, "Canvas scene exceeds 4 MiB")
	}
	if !utf8.Valid(data) {
		return viewError(CodeValidation, "Canvas scene is not UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var scene CanvasScene
	totalSegments := 0
	totalText := 0

	ops := func() error {
		return canvasArray(d, &scene.Ops, MaxCanvasOps, func(op *CanvasOp) error {
			points := func() error {
				return canvasFloat32Array(d, &op.Points, MaxCanvasPathSegments*2)
			}
			segs := func() error {
				return canvasArray(d, &op.Segments, MaxCanvasPathSegments, func(seg *PathSeg) error {
					args := func() error {
						return canvasFloat32Array(d, &seg.Args, 6)
					}
					return canvasFields{
						{"op", &seg.Op},
						{"args", args},
					}.read(d, 1)
				})
			}
			f := canvasFields{
				{"kind", &op.Kind},
				{"x", &op.X},
				{"y", &op.Y},
				{"w", &op.W},
				{"h", &op.H},
				{"radius", &op.Radius},
				{"cx", &op.CX},
				{"cy", &op.CY},
				{"r", &op.R},
				{"rx", &op.RX},
				{"ry", &op.RY},
				{"points", points},
				{"segments", segs},
				{"fill", &op.Fill},
				{"stroke", &op.Stroke},
				{"strokeWidth", &op.StrokeWidth},
				{"dashed", &op.Dashed},
				{"arrowEnd", &op.ArrowEnd},
				{"fillRule", &op.FillRule},
				{"text", &op.Text},
				{"fontSize", &op.FontSize},
				{"maxWidth", &op.MaxWidth},
				{"bold", &op.Bold},
				{"align", &op.Align},
				{"color", &op.Color},
			}
			if err := f.read(d, 1); err != nil {
				return err
			}
			if len(op.Points) > 0 {
				totalSegments += len(op.Points) / 2
			}
			if len(op.Segments) > 0 {
				totalSegments += len(op.Segments)
			}
			if totalSegments > MaxCanvasTotalSegments {
				return viewError(CodeLimit, "Canvas total path segments exceed %d", MaxCanvasTotalSegments)
			}
			if len(op.Text) > MaxCanvasTextSingle {
				return viewError(CodeLimit, "Canvas text op exceeds limit")
			}
			totalText += len(op.Text)
			if totalText > MaxCanvasTextTotal {
				return viewError(CodeLimit, "Canvas text exceeds 256 KiB")
			}
			return nil
		})
	}

	hits := func() error {
		return canvasArray(d, &scene.HitRegions, MaxCanvasHitRegions, func(h *HitRegion) error {
			return canvasFields{
				{"id", &h.ID},
				{"x", &h.X},
				{"y", &h.Y},
				{"w", &h.W},
				{"h", &h.H},
				{"cursor", &h.Cursor},
				{"hoverStroke", &h.HoverStroke},
				{"tooltip", &h.Tooltip},
				{"draggable", &h.Draggable},
			}.read(d, 5)
		})
	}

	fields := canvasFields{
		{"sessionId", &scene.SessionID},
		{"viewId", &scene.ViewID},
		{"nodeId", &scene.NodeID},
		{"revision", &scene.Revision},
		{"viewVersion", &scene.ViewVersion},
		{"sceneVersion", &scene.SceneVersion},
		{"ops", ops},
		{"hitRegions", hits},
	}
	if err := fields.read(d, 7); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return viewError(CodeValidation, "Trailing canvas scene data")
	}
	*s = scene
	return nil
}

func decodeStrictCanvasClickPayload(raw []byte) (CanvasClickPayload, error) {
	if !utf8.Valid(raw) {
		return CanvasClickPayload{}, viewError(CodeValidation, "Invalid canvas click payload")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var p CanvasClickPayload
	fields := canvasFields{
		{"sceneVersion", &p.SceneVersion},
		{"x", &p.X},
		{"y", &p.Y},
		{"viewX", &p.ViewX},
		{"viewY", &p.ViewY},
		{"zoom", &p.Zoom},
		{"hitId", &p.HitID},
		{"button", &p.Button},
	}
	if err := fields.read(d, 6); err != nil {
		return CanvasClickPayload{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return CanvasClickPayload{}, viewError(CodeValidation, "Trailing canvas click data")
	}
	return p, nil
}

func decodeStrictCanvasDragPayload(raw []byte) (CanvasDragPayload, error) {
	if !utf8.Valid(raw) {
		return CanvasDragPayload{}, viewError(CodeValidation, "Invalid canvas drag payload")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var p CanvasDragPayload
	fields := canvasFields{
		{"hitId", &p.HitID},
		{"sceneVersion", &p.SceneVersion},
		{"startX", &p.StartX},
		{"startY", &p.StartY},
		{"x", &p.X},
		{"y", &p.Y},
	}
	if err := fields.read(d, 6); err != nil {
		return CanvasDragPayload{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return CanvasDragPayload{}, viewError(CodeValidation, "Trailing canvas drag data")
	}
	return p, nil
}

func canvasArray[T any](d *json.Decoder, out *[]T, limit int, read func(*T) error) error {
	tok, err := d.Token()
	if err != nil {
		return viewError(CodeValidation, "Malformed canvas array")
	}
	if tok == nil {
		*out = nil
		return nil
	}
	if tok != json.Delim('[') {
		return viewError(CodeValidation, "Expected canvas array")
	}
	result := make([]T, 0, min(8, limit))
	for d.More() {
		if len(result) >= limit {
			return viewError(CodeLimit, "Canvas array exceeds limit %d", limit)
		}
		var zero T
		result = append(result, zero)
		if err := read(&result[len(result)-1]); err != nil {
			return err
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim(']') {
		return viewError(CodeValidation, "Malformed canvas array")
	}
	*out = result
	return nil
}

func canvasFloat32Array(d *json.Decoder, out *[]float32, limit int) error {
	return canvasArray(d, out, limit, func(dst *float32) error {
		tok, err := d.Token()
		if err != nil {
			return viewError(CodeValidation, "Invalid canvas number")
		}
		num, ok := tok.(json.Number)
		if !ok {
			return viewError(CodeValidation, "Expected canvas number")
		}
		f, err := strconv.ParseFloat(string(num), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return viewError(CodeValidation, "Invalid canvas float")
		}
		*dst = float32(f)
		return nil
	})
}

type canvasFields []struct {
	name string
	dst  any
}

func (fields canvasFields) read(d *json.Decoder, required int) error {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return viewError(CodeValidation, "Expected canvas object")
	}
	var seen uint64
	for d.More() {
		key, err := d.Token()
		i := 0
		for i < len(fields) && fields[i].name != key {
			i++
		}
		if err != nil || i == len(fields) || seen&(uint64(1)<<i) != 0 {
			return viewError(CodeValidation, "Invalid or duplicate canvas field")
		}
		seen |= uint64(1) << i
		if read, ok := fields[i].dst.(func() error); ok {
			if err := read(); err != nil {
				return err
			}
			continue
		}
		tok, err := d.Token()
		var ok bool
		switch value := fields[i].dst.(type) {
		case *string:
			*value, ok = tok.(string)
		case *bool:
			*value, ok = tok.(bool)
		case *uint64:
			var x json.Number
			x, ok = tok.(json.Number)
			if ok {
				*value, err = strconv.ParseUint(string(x), 10, 64)
			}
		case *float32:
			var x json.Number
			x, ok = tok.(json.Number)
			if ok {
				var f float64
				f, err = strconv.ParseFloat(string(x), 64)
				if err == nil && (math.IsNaN(f) || math.IsInf(f, 0)) {
					ok = false
				} else {
					*value = float32(f)
				}
			}
		}
		if !ok || err != nil {
			return viewError(CodeValidation, "Invalid canvas field %q", key)
		}
	}
	mask := (uint64(1) << required) - 1
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || seen&mask != mask {
		return viewError(CodeValidation, "Incomplete canvas object")
	}
	return nil
}
