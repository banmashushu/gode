package godeplugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"unicode/utf8"
)

// DecodeBitmapRenderResult strictly decodes and validates a surface/bitmapRender
// reply, enforcing size limits, UTF-8 validity, exact field names, and required fields.
func DecodeBitmapRenderResult(req BitmapRenderRequest, raw json.RawMessage) (BitmapRenderResult, error) {
	var res BitmapRenderResult
	if err := res.UnmarshalJSON(raw); err != nil {
		return BitmapRenderResult{}, err
	}
	if err := ValidateBitmapResult(req, res); err != nil {
		return BitmapRenderResult{}, err
	}
	return res, nil
}

func (r *BitmapRenderResult) UnmarshalJSON(data []byte) error {
	if len(data) > MaxBitmapJSONBytes {
		return viewError(CodeLimit, "Bitmap render response exceeds 4 MiB")
	}
	if !utf8.Valid(data) {
		return viewError(CodeValidation, "Bitmap render response is not UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var res BitmapRenderResult
	var pngB64 string
	fields := bitmapFields{
		{"sessionId", &res.SessionID},
		{"viewId", &res.ViewID},
		{"nodeId", &res.NodeID},
		{"revision", &res.Revision},
		{"viewVersion", &res.ViewVersion},
		{"frameSeq", &res.FrameSeq},
		{"transport", &res.Transport},
		{"width", &res.Width},
		{"height", &res.Height},
		{"pngData", &pngB64},
		{"bufferId", &res.BufferID},
		{"slot", &res.Slot},
		{"byteLength", &res.ByteLength},
	}
	if err := fields.read(d, 9); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return viewError(CodeValidation, "Trailing bitmap render data")
	}
	if pngB64 != "" {
		maxB64 := ((MaxBitmapInlinePNG + 2) / 3) * 4
		if len(pngB64) > maxB64 {
			return viewError(CodeLimit, "Bitmap PNG payload exceeds 2 MiB")
		}
		rawPNG, err := base64.StdEncoding.DecodeString(pngB64)
		if err != nil || len(rawPNG) > MaxBitmapInlinePNG {
			return viewError(CodeValidation, "Invalid bitmap PNG base64")
		}
		res.PNGData = rawPNG
	}
	*r = res
	return nil
}

func decodeStrictBitmapRequest(raw []byte) (BitmapRenderRequest, error) {
	if len(raw) > MaxViewBytes || !utf8.Valid(raw) {
		return BitmapRenderRequest{}, viewError(CodeInvalidParams, "Invalid bitmap render request")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var req BitmapRenderRequest
	fields := bitmapFields{
		{"sessionId", &req.SessionID},
		{"viewId", &req.ViewID},
		{"nodeId", &req.NodeID},
		{"revision", &req.Revision},
		{"viewVersion", &req.ViewVersion},
		{"frameSeq", &req.FrameSeq},
		{"logicalWidth", &req.LogicalWidth},
		{"logicalHeight", &req.LogicalHeight},
		{"pixelWidth", &req.PixelWidth},
		{"pixelHeight", &req.PixelHeight},
		{"scale", &req.Scale},
		{"dark", &req.Dark},
		{"transport", &req.Transport},
		{"bufferId", &req.BufferID},
		{"slot", &req.Slot},
	}
	if err := fields.read(d, 12); err != nil {
		return BitmapRenderRequest{}, viewError(CodeInvalidParams, "Invalid bitmap render request: %v", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return BitmapRenderRequest{}, viewError(CodeInvalidParams, "Trailing bitmap render request data")
	}
	return req, nil
}

func decodeStrictBitmapPointerPayload(raw []byte) (BitmapPointerPayload, error) {
	if !utf8.Valid(raw) {
		return BitmapPointerPayload{}, viewError(CodeValidation, "Invalid bitmap pointer payload")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var p BitmapPointerPayload
	fields := bitmapFields{
		{"frameSeq", &p.FrameSeq},
		{"action", &p.Action},
		{"button", &p.Button},
		{"x", &p.X},
		{"y", &p.Y},
		{"pixelX", &p.PixelX},
		{"pixelY", &p.PixelY},
		{"scale", &p.Scale},
	}
	if err := fields.read(d, 8); err != nil {
		return BitmapPointerPayload{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return BitmapPointerPayload{}, viewError(CodeValidation, "Trailing bitmap pointer payload")
	}
	return p, nil
}

func decodeStrictBitmapWheelPayload(raw []byte) (BitmapWheelPayload, error) {
	if !utf8.Valid(raw) {
		return BitmapWheelPayload{}, viewError(CodeValidation, "Invalid bitmap wheel payload")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var p BitmapWheelPayload
	fields := bitmapFields{
		{"frameSeq", &p.FrameSeq},
		{"x", &p.X},
		{"y", &p.Y},
		{"pixelX", &p.PixelX},
		{"pixelY", &p.PixelY},
		{"dx", &p.DX},
		{"dy", &p.DY},
		{"zoom", &p.Zoom},
	}
	if err := fields.read(d, 7); err != nil {
		return BitmapWheelPayload{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return BitmapWheelPayload{}, viewError(CodeValidation, "Trailing bitmap wheel payload")
	}
	return p, nil
}

type bitmapFields []struct {
	name string
	dst  any
}

func (fields bitmapFields) read(d *json.Decoder, required int) error {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return viewError(CodeValidation, "Expected bitmap object")
	}
	var seen uint64
	for d.More() {
		key, err := d.Token()
		i := 0
		for i < len(fields) && fields[i].name != key {
			i++
		}
		if err != nil || i == len(fields) || seen&(uint64(1)<<i) != 0 {
			return viewError(CodeValidation, "Invalid or duplicate bitmap field")
		}
		seen |= uint64(1) << i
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
		case *int:
			var x json.Number
			x, ok = tok.(json.Number)
			if ok {
				*value, err = strconv.Atoi(string(x))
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
			return viewError(CodeValidation, "Invalid bitmap field %q", key)
		}
	}
	mask := (uint64(1) << required) - 1
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || seen&mask != mask {
		return viewError(CodeValidation, "Incomplete bitmap object")
	}
	return nil
}
