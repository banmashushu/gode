package godeplugin

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	MaxCanvasWorld         = 32768
	MaxCanvasOps           = 8192
	MaxCanvasPathSegments  = 1024
	MaxCanvasTotalSegments = 32768
	MaxCanvasHitRegions    = 4096
	MaxCanvasTextSingle    = 4096
	MaxCanvasTextTotal     = 256 << 10
	MaxCanvasStackDepth    = 16
)

// CanvasProvider is implemented by sessions that render a native ui.canvas/1 node.
// Canvas is read-only and may run concurrently (up to 2 per view), never during
// a model mutation.
type CanvasProvider interface {
	Canvas(context.Context, CanvasRequest) (CanvasScene, error)
}

type CanvasProps struct {
	Label        string  `json:"label,omitempty"`
	WorldWidth   float32 `json:"worldWidth"`
	WorldHeight  float32 `json:"worldHeight"`
	MinZoom      float32 `json:"minZoom,omitempty"`
	MaxZoom      float32 `json:"maxZoom,omitempty"`
	GridStyle    string  `json:"gridStyle,omitempty"` // "", "none", "dots", "lines"
	GridSpacing  float32 `json:"gridSpacing,omitempty"`
	PanZoom      bool    `json:"panZoom,omitempty"`
	Interactive  bool    `json:"interactive,omitempty"`
	SceneVersion uint64  `json:"sceneVersion"`
}

type CanvasRequest struct {
	SessionID    string `json:"sessionId"`
	ViewID       string `json:"viewId"`
	NodeID       string `json:"nodeId"`
	Revision     uint64 `json:"revision"`
	ViewVersion  uint64 `json:"viewVersion"`
	SceneVersion uint64 `json:"sceneVersion"`
}

type PathSeg struct {
	Op   string    `json:"op"` // "M", "L", "Q", "C", "Z"
	Args []float32 `json:"args,omitempty"`
}

type CanvasOp struct {
	Kind        string    `json:"kind"` // "rect", "circle", "ellipse", "line", "polyline", "path", "text", "clipPush", "clipPop"
	X           float32   `json:"x,omitempty"`
	Y           float32   `json:"y,omitempty"`
	W           float32   `json:"w,omitempty"`
	H           float32   `json:"h,omitempty"`
	Radius      float32   `json:"radius,omitempty"`
	CX          float32   `json:"cx,omitempty"`
	CY          float32   `json:"cy,omitempty"`
	R           float32   `json:"r,omitempty"`
	RX          float32   `json:"rx,omitempty"`
	RY          float32   `json:"ry,omitempty"`
	Points      []float32 `json:"points,omitempty"`
	Segments    []PathSeg `json:"segments,omitempty"`
	Fill        string    `json:"fill,omitempty"`
	Stroke      string    `json:"stroke,omitempty"`
	StrokeWidth float32   `json:"strokeWidth,omitempty"`
	Dashed      bool      `json:"dashed,omitempty"`
	ArrowEnd    bool      `json:"arrowEnd,omitempty"`
	FillRule    string    `json:"fillRule,omitempty"` // "", "nonzero", "evenodd"
	Text        string    `json:"text,omitempty"`
	FontSize    float32   `json:"fontSize,omitempty"`
	MaxWidth    float32   `json:"maxWidth,omitempty"`
	Bold        bool      `json:"bold,omitempty"`
	Align       string    `json:"align,omitempty"` // "", "left", "center", "right"
	Color       string    `json:"color,omitempty"`
}

type HitRegion struct {
	ID          string  `json:"id"`
	X           float32 `json:"x"`
	Y           float32 `json:"y"`
	W           float32 `json:"w"`
	H           float32 `json:"h"`
	Cursor      string  `json:"cursor,omitempty"`
	HoverStroke string  `json:"hoverStroke,omitempty"`
	Tooltip     string  `json:"tooltip,omitempty"`
	Draggable   bool    `json:"draggable,omitempty"`
}

type CanvasScene struct {
	SessionID    string      `json:"sessionId"`
	ViewID       string      `json:"viewId"`
	NodeID       string      `json:"nodeId"`
	Revision     uint64      `json:"revision"`
	ViewVersion  uint64      `json:"viewVersion"`
	SceneVersion uint64      `json:"sceneVersion"`
	Ops          []CanvasOp  `json:"ops"`
	HitRegions   []HitRegion `json:"hitRegions,omitempty"`
}

type CanvasClickPayload struct {
	HitID        string  `json:"hitId,omitempty"`
	SceneVersion uint64  `json:"sceneVersion"`
	X            float32 `json:"x"`
	Y            float32 `json:"y"`
	ViewX        float32 `json:"viewX"`
	ViewY        float32 `json:"viewY"`
	Zoom         float32 `json:"zoom"`
	Button       string  `json:"button,omitempty"` // "left", "right", "middle"
}

type CanvasDragPayload struct {
	HitID        string  `json:"hitId"`
	SceneVersion uint64  `json:"sceneVersion"`
	StartX       float32 `json:"startX"`
	StartY       float32 `json:"startY"`
	X            float32 `json:"x"`
	Y            float32 `json:"y"`
}

// CanvasBuilder constructs validated CanvasOp and HitRegion slices cleanly in Go.
type CanvasBuilder struct {
	ops  []CanvasOp
	hits []HitRegion
}

func NewCanvasBuilder() *CanvasBuilder {
	return &CanvasBuilder{}
}

func (b *CanvasBuilder) Rect(x, y, w, h, radius float32, fill, stroke string, strokeWidth float32, dashed bool) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{
		Kind: "rect", X: x, Y: y, W: w, H: h, Radius: radius,
		Fill: fill, Stroke: stroke, StrokeWidth: strokeWidth, Dashed: dashed,
	})
	return b
}

func (b *CanvasBuilder) Circle(cx, cy, r float32, fill, stroke string, strokeWidth float32) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{
		Kind: "circle", CX: cx, CY: cy, R: r,
		Fill: fill, Stroke: stroke, StrokeWidth: strokeWidth,
	})
	return b
}

func (b *CanvasBuilder) Ellipse(cx, cy, rx, ry float32, fill, stroke string, strokeWidth float32) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{
		Kind: "ellipse", CX: cx, CY: cy, RX: rx, RY: ry,
		Fill: fill, Stroke: stroke, StrokeWidth: strokeWidth,
	})
	return b
}

func (b *CanvasBuilder) Line(x0, y0, x1, y1 float32, stroke string, strokeWidth float32, dashed, arrowEnd bool) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{
		Kind: "line", Points: []float32{x0, y0, x1, y1},
		Stroke: stroke, StrokeWidth: strokeWidth, Dashed: dashed, ArrowEnd: arrowEnd,
	})
	return b
}

func (b *CanvasBuilder) Polyline(points []float32, stroke string, strokeWidth float32, dashed, arrowEnd bool) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{
		Kind: "polyline", Points: slices.Clone(points),
		Stroke: stroke, StrokeWidth: strokeWidth, Dashed: dashed, ArrowEnd: arrowEnd,
	})
	return b
}

func (b *CanvasBuilder) Path(segs []PathSeg, fill, stroke string, strokeWidth float32) *CanvasBuilder {
	cp := make([]PathSeg, len(segs))
	for i, s := range segs {
		cp[i] = PathSeg{Op: s.Op, Args: slices.Clone(s.Args)}
	}
	b.ops = append(b.ops, CanvasOp{
		Kind: "path", Segments: cp, Fill: fill, Stroke: stroke, StrokeWidth: strokeWidth,
	})
	return b
}

func (b *CanvasBuilder) Text(x, y float32, text string, fontSize, maxWidth float32, bold bool, align, color string) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{
		Kind: "text", X: x, Y: y, Text: text, FontSize: fontSize, MaxWidth: maxWidth,
		Bold: bold, Align: align, Color: color,
	})
	return b
}

func (b *CanvasBuilder) ClipPush(x, y, w, h, radius float32) *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{Kind: "clipPush", X: x, Y: y, W: w, H: h, Radius: radius})
	return b
}

func (b *CanvasBuilder) ClipPop() *CanvasBuilder {
	b.ops = append(b.ops, CanvasOp{Kind: "clipPop"})
	return b
}

func (b *CanvasBuilder) HitBox(id string, x, y, w, h float32, cursor, hoverStroke, tooltip string, draggable bool) *CanvasBuilder {
	b.hits = append(b.hits, HitRegion{
		ID: id, X: x, Y: y, W: w, H: h,
		Cursor: cursor, HoverStroke: hoverStroke, Tooltip: tooltip, Draggable: draggable,
	})
	return b
}

func (b *CanvasBuilder) Build() ([]CanvasOp, []HitRegion) {
	return b.ops, b.hits
}

func validCanvasColor(c string) bool {
	if c == "" {
		return true
	}
	switch c {
	case "theme:bg", "theme:surface", "theme:border", "theme:text", "theme:textMuted",
		"theme:accent", "theme:success", "theme:warning", "theme:error", "theme:selection":
		return true
	}
	if c[0] != '#' || (len(c) != 7 && len(c) != 9) {
		return false
	}
	for i := 1; i < len(c); i++ {
		ch := c[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

func validCanvasCursor(c string) bool {
	switch c {
	case "", "default", "pointer", "grab", "move", "crosshair", "ew-resize", "ns-resize":
		return true
	}
	return false
}

func validCanvasCoord(v float32) bool {
	return !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) && v >= -MaxCanvasWorld && v <= MaxCanvasWorld
}

func HasCanvas(root *Node) bool {
	if root == nil {
		return false
	}
	if root.Type == "canvas" {
		return true
	}
	for i := range root.Children {
		if HasCanvas(&root.Children[i]) {
			return true
		}
	}
	return false
}

func IsCanvasReadOnlyEvent(typ string) bool {
	return typ == "canvas.click" || typ == "canvas.dblclick" || typ == "canvas.contextMenu"
}

func canvasReadOnlyEvent(typ string) bool {
	return IsCanvasReadOnlyEvent(typ)
}

func validateCanvasControl(n *Node) error {
	cp := n.Props.Canvas
	if cp == nil {
		return viewError(CodeValidation, "Missing canvas props on %s", n.ID)
	}
	if !finiteRange(float64(cp.WorldWidth), 1, MaxCanvasWorld) || !finiteRange(float64(cp.WorldHeight), 1, MaxCanvasWorld) {
		return viewError(CodeValidation, "Invalid canvas world size on %s", n.ID)
	}
	if cp.MinZoom != 0 && !finiteRange(float64(cp.MinZoom), 0.05, 1.0) {
		return viewError(CodeValidation, "Invalid canvas minZoom on %s", n.ID)
	}
	if cp.MaxZoom != 0 && !finiteRange(float64(cp.MaxZoom), 1.0, 16.0) {
		return viewError(CodeValidation, "Invalid canvas maxZoom on %s", n.ID)
	}
	if cp.MinZoom != 0 && cp.MaxZoom != 0 && cp.MinZoom > cp.MaxZoom {
		return viewError(CodeValidation, "Canvas minZoom exceeds maxZoom on %s", n.ID)
	}
	switch cp.GridStyle {
	case "", "none", "dots", "lines":
	default:
		return viewError(CodeValidation, "Invalid canvas gridStyle on %s", n.ID)
	}
	if cp.GridSpacing != 0 && !finiteRange(float64(cp.GridSpacing), 4, 512) {
		return viewError(CodeValidation, "Invalid canvas gridSpacing on %s", n.ID)
	}
	if cp.SceneVersion == 0 || cp.SceneVersion > 1<<53-1 {
		return viewError(CodeValidation, "Canvas %s requires sceneVersion >= 1", n.ID)
	}
	seen := make(map[string]bool, len(n.Events))
	for _, ev := range n.Events {
		switch ev {
		case "canvas.click", "canvas.dblclick", "canvas.dragEnd", "canvas.contextMenu":
		default:
			return viewError(CodeValidation, "Invalid canvas event %q on %s", ev, n.ID)
		}
		if seen[ev] {
			return viewError(CodeValidation, "Duplicate canvas event %q on %s", ev, n.ID)
		}
		seen[ev] = true
	}
	return nil
}

func validateCanvasEvent(n *Node, event EventRequest, effectiveReadOnly bool) error {
	if n.Props.Canvas == nil || !n.Props.Canvas.Interactive {
		return viewError(CodeForbidden, "Canvas %s is not interactive", n.ID)
	}
	if event.Type == "canvas.dragEnd" {
		if effectiveReadOnly {
			return viewError(CodeForbidden, "Read-only canvas %s", n.ID)
		}
		p, err := decodeStrictCanvasDragPayload(event.Payload)
		if err != nil || !ValidSurfaceID(p.HitID) ||
			p.SceneVersion == 0 || !validCanvasCoord(p.StartX) || !validCanvasCoord(p.StartY) ||
			!validCanvasCoord(p.X) || !validCanvasCoord(p.Y) {
			return viewError(CodeValidation, "Invalid canvas.dragEnd payload on %s", n.ID)
		}
		if p.SceneVersion != n.Props.Canvas.SceneVersion {
			return viewError(CodeStale, "Stale canvas sceneVersion on %s", n.ID)
		}
		return nil
	}
	p, err := decodeStrictCanvasClickPayload(event.Payload)
	if err != nil || p.SceneVersion == 0 ||
		(p.HitID != "" && !ValidSurfaceID(p.HitID)) ||
		!validCanvasCoord(p.X) || !validCanvasCoord(p.Y) ||
		!finiteRange(float64(p.ViewX), -MaxCanvasWorld, MaxCanvasWorld) ||
		!finiteRange(float64(p.ViewY), -MaxCanvasWorld, MaxCanvasWorld) ||
		!finiteRange(float64(p.Zoom), 0.01, 32.0) {
		return viewError(CodeValidation, "Invalid %s payload on %s", event.Type, n.ID)
	}
	if p.SceneVersion != n.Props.Canvas.SceneVersion {
		return viewError(CodeStale, "Stale canvas sceneVersion on %s", n.ID)
	}
	switch p.Button {
	case "", "left", "right", "middle":
	default:
		return viewError(CodeValidation, "Invalid canvas mouse button %q", p.Button)
	}
	return nil
}

// CollectCanvasSceneVersions returns the sceneVersion of every canvas node in root.
func CollectCanvasSceneVersions(root *Node) map[string]uint64 {
	var out map[string]uint64
	var walk func(*Node)
	walk = func(n *Node) {
		if n == nil {
			return
		}
		if n.Type == "canvas" && n.Props.Canvas != nil {
			if out == nil {
				out = make(map[string]uint64)
			}
			out[n.ID] = n.Props.Canvas.SceneVersion
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(root)
	return out
}

// CheckCanvasSceneVersions rejects any canvas node whose sceneVersion regressed
// below the previously observed version in the same view.
func CheckCanvasSceneVersions(prev map[string]uint64, root *Node) error {
	if len(prev) == 0 {
		return nil
	}
	var walk func(*Node) error
	walk = func(n *Node) error {
		if n == nil {
			return nil
		}
		if n.Type == "canvas" && n.Props.Canvas != nil {
			if old, ok := prev[n.ID]; ok && n.Props.Canvas.SceneVersion < old {
				return viewError(CodeStale, "Canvas %s sceneVersion regressed", n.ID)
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

func ValidateCanvasRequest(req CanvasRequest) error {
	if !ValidSurfaceID(req.SessionID) || !ValidSurfaceID(req.ViewID) || !ValidSurfaceID(req.NodeID) ||
		req.Revision > 1<<53-1 || req.ViewVersion == 0 || req.ViewVersion > 1<<53-1 ||
		req.SceneVersion == 0 || req.SceneVersion > 1<<53-1 {
		return viewError(CodeInvalidParams, "Invalid canvas request")
	}
	return nil
}

func ValidateCanvasScene(req CanvasRequest, scene CanvasScene) error {
	if scene.SessionID != req.SessionID || scene.ViewID != req.ViewID || scene.NodeID != req.NodeID ||
		scene.Revision != req.Revision || scene.ViewVersion != req.ViewVersion || scene.SceneVersion != req.SceneVersion {
		return viewError(CodeStale, "Canvas scene header mismatch")
	}
	if len(scene.Ops) > MaxCanvasOps {
		return viewError(CodeLimit, "Canvas exceeds %d ops", MaxCanvasOps)
	}
	if len(scene.HitRegions) > MaxCanvasHitRegions {
		return viewError(CodeLimit, "Canvas exceeds %d hit regions", MaxCanvasHitRegions)
	}
	clipDepth := 0
	totalSegments := 0
	totalText := 0
	for i, op := range scene.Ops {
		if !validCanvasColor(op.Fill) || !validCanvasColor(op.Stroke) || !validCanvasColor(op.Color) {
			return viewError(CodeValidation, "Invalid color on canvas op %d", i)
		}
		if !finiteRange(float64(op.StrokeWidth), 0, 256) {
			return viewError(CodeValidation, "Invalid strokeWidth on canvas op %d", i)
		}
		if err := validateCanvasOpOwnership(op, i); err != nil {
			return err
		}
		switch op.Kind {
		case "rect":
			if !validCanvasCoord(op.X) || !validCanvasCoord(op.Y) || !finiteRange(float64(op.W), 0, MaxCanvasWorld) ||
				!finiteRange(float64(op.H), 0, MaxCanvasWorld) || !finiteRange(float64(op.Radius), 0, 1024) {
				return viewError(CodeValidation, "Invalid rect op %d", i)
			}
		case "circle":
			if !validCanvasCoord(op.CX) || !validCanvasCoord(op.CY) || !finiteRange(float64(op.R), 0, MaxCanvasWorld) {
				return viewError(CodeValidation, "Invalid circle op %d", i)
			}
		case "ellipse":
			if !validCanvasCoord(op.CX) || !validCanvasCoord(op.CY) || !finiteRange(float64(op.RX), 0, MaxCanvasWorld) ||
				!finiteRange(float64(op.RY), 0, MaxCanvasWorld) {
				return viewError(CodeValidation, "Invalid ellipse op %d", i)
			}
		case "line", "polyline":
			if len(op.Points) < 4 || len(op.Points)%2 != 0 || len(op.Points)/2 > MaxCanvasPathSegments {
				return viewError(CodeValidation, "Invalid %s points on op %d", op.Kind, i)
			}
			totalSegments += len(op.Points) / 2
			if totalSegments > MaxCanvasTotalSegments {
				return viewError(CodeLimit, "Canvas total path segments exceed %d", MaxCanvasTotalSegments)
			}
			for _, pt := range op.Points {
				if !validCanvasCoord(pt) {
					return viewError(CodeValidation, "Invalid coordinate in %s op %d", op.Kind, i)
				}
			}
		case "path":
			if len(op.Segments) == 0 || len(op.Segments) > MaxCanvasPathSegments || op.Segments[0].Op != "M" {
				return viewError(CodeValidation, "Invalid path segments on op %d", i)
			}
			totalSegments += len(op.Segments)
			if totalSegments > MaxCanvasTotalSegments {
				return viewError(CodeLimit, "Canvas total path segments exceed %d", MaxCanvasTotalSegments)
			}
			switch op.FillRule {
			case "", "nonzero", "evenodd":
			default:
				return viewError(CodeValidation, "Invalid fillRule on op %d", i)
			}
			for _, seg := range op.Segments {
				wantArgs := -1
				switch seg.Op {
				case "M", "L":
					wantArgs = 2
				case "Q":
					wantArgs = 4
				case "C":
					wantArgs = 6
				case "Z":
					wantArgs = 0
				}
				if wantArgs < 0 || len(seg.Args) != wantArgs {
					return viewError(CodeValidation, "Invalid path segment %q on op %d", seg.Op, i)
				}
				for _, a := range seg.Args {
					if !validCanvasCoord(a) {
						return viewError(CodeValidation, "Invalid path coordinate on op %d", i)
					}
				}
			}
		case "text":
			if !validCanvasCoord(op.X) || !validCanvasCoord(op.Y) || !utf8.ValidString(op.Text) ||
				len(op.Text) > MaxCanvasTextSingle || !finiteRange(float64(op.FontSize), 0, 256) ||
				!finiteRange(float64(op.MaxWidth), 0, MaxCanvasWorld) {
				return viewError(CodeValidation, "Invalid text op %d", i)
			}
			switch op.Align {
			case "", "left", "center", "right":
			default:
				return viewError(CodeValidation, "Invalid text align on op %d", i)
			}
			totalText += len(op.Text)
			if totalText > MaxCanvasTextTotal {
				return viewError(CodeLimit, "Canvas text exceeds 256 KiB")
			}
		case "clipPush":
			clipDepth++
			if clipDepth > MaxCanvasStackDepth {
				return viewError(CodeLimit, "Canvas clip nesting exceeds %d", MaxCanvasStackDepth)
			}
			if !validCanvasCoord(op.X) || !validCanvasCoord(op.Y) || !finiteRange(float64(op.W), 0, MaxCanvasWorld) ||
				!finiteRange(float64(op.H), 0, MaxCanvasWorld) || !finiteRange(float64(op.Radius), 0, 1024) {
				return viewError(CodeValidation, "Invalid clipPush op %d", i)
			}
		case "clipPop":
			if clipDepth == 0 {
				return viewError(CodeValidation, "Unbalanced clipPop at op %d", i)
			}
			clipDepth--
		default:
			return viewError(CodeValidation, "Unknown canvas op %q", op.Kind)
		}
	}
	if clipDepth != 0 {
		return viewError(CodeValidation, "Unclosed clipPush in canvas scene")
	}
	seenHits := make(map[string]bool, len(scene.HitRegions))
	for i, h := range scene.HitRegions {
		if !ValidSurfaceID(h.ID) || seenHits[h.ID] || !validCanvasCoord(h.X) || !validCanvasCoord(h.Y) ||
			!finiteRange(float64(h.W), 0.001, MaxCanvasWorld) || !finiteRange(float64(h.H), 0.001, MaxCanvasWorld) ||
			!validCanvasCursor(h.Cursor) || !validCanvasColor(h.HoverStroke) ||
			len(h.Tooltip) > 256 || !utf8.ValidString(h.Tooltip) {
			return viewError(CodeValidation, "Invalid or duplicate hitRegion %d", i)
		}
		seenHits[h.ID] = true
	}
	raw, err := json.Marshal(scene)
	if err != nil {
		return viewError(CodeValidation, "Invalid canvas scene encoding")
	}
	if len(raw) > MaxCanvasBytes {
		return viewError(CodeLimit, "Canvas scene exceeds 4 MiB")
	}
	return nil
}

func cloneCanvasScene(s CanvasScene) CanvasScene {
	s.Ops = slices.Clone(s.Ops)
	for i := range s.Ops {
		s.Ops[i].Points = slices.Clone(s.Ops[i].Points)
		if len(s.Ops[i].Segments) > 0 {
			segs := slices.Clone(s.Ops[i].Segments)
			for j := range segs {
				segs[j].Args = slices.Clone(segs[j].Args)
			}
			s.Ops[i].Segments = segs
		}
	}
	s.HitRegions = slices.Clone(s.HitRegions)
	return s
}

func (s *editorSession) fetchCanvas(ctx context.Context, raw json.RawMessage) (CanvasScene, error) {
	var req CanvasRequest
	if !utf8.Valid(raw) || json.Unmarshal(raw, &req) != nil {
		return CanvasScene{}, viewError(CodeInvalidParams, "Invalid canvas request")
	}
	if err := ValidateCanvasRequest(req); err != nil {
		return CanvasScene{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	provider, done, err := s.beginCanvasRead(ctx, req, cancel)
	if err != nil {
		return CanvasScene{}, err
	}
	defer close(done)
	scene, err := provider.Canvas(ctx, req)
	if ctx.Err() != nil {
		return CanvasScene{}, ctx.Err()
	}
	if err != nil {
		return CanvasScene{}, err
	}
	if err := ValidateCanvasScene(req, scene); err != nil {
		return CanvasScene{}, err
	}
	scene = cloneCanvasScene(scene)
	if err := ctx.Err(); err != nil {
		return CanvasScene{}, err
	}
	return scene, nil
}

func (s *editorSession) beginCanvasRead(ctx context.Context, req CanvasRequest, cancel context.CancelFunc) (CanvasProvider, chan struct{}, error) {
	if err := s.enter(ctx); err != nil {
		return nil, nil, err
	}
	defer func() { <-s.gate }()
	if s.closed || s.model == nil {
		return nil, nil, viewError(CodeExpired, "No active document")
	}
	provider, ok := s.model.(CanvasProvider)
	if !slices.Contains(s.renderCaps, CapabilityCanvas) || !ok {
		return nil, nil, viewError(CodeUnsupported, "Canvas provider not negotiated")
	}
	v, ok := s.views[req.ViewID]
	if !ok {
		return nil, nil, viewError(CodeExpired, "Unknown canvas view")
	}
	if v.Root == nil || req.Revision != s.state.Revision || req.Revision != v.Revision || req.ViewVersion != v.ViewVersion {
		return nil, nil, viewError(CodeStale, "Stale canvas request")
	}
	node := findCanvasNode(v.Root, req.NodeID)
	if node == nil || node.Props.Canvas == nil {
		return nil, nil, viewError(CodeValidation, "Unknown canvas node %q", req.NodeID)
	}
	if node.Props.Canvas.SceneVersion != req.SceneVersion {
		return nil, nil, viewError(CodeStale, "Stale canvas sceneVersion")
	}
	done, err := s.admitReadLocked("canvas", req.ViewID, req.NodeID, 2, false, cancel)
	if err != nil {
		return nil, nil, err
	}
	return provider, done, nil
}

func findCanvasNode(n *Node, id string) *Node {
	if n == nil {
		return nil
	}
	if n.ID == id && n.Type == "canvas" {
		return n
	}
	for i := range n.Children {
		if got := findCanvasNode(&n.Children[i], id); got != nil {
			return got
		}
	}
	return nil
}

func validateCanvasOpOwnership(op CanvasOp, i int) error {
	switch op.Kind {
	case "rect":
		if len(op.Points) > 0 || len(op.Segments) > 0 || op.Text != "" || op.R != 0 || op.RX != 0 || op.RY != 0 || op.ArrowEnd || op.FillRule != "" || op.Color != "" {
			return viewError(CodeValidation, "Unexpected fields on rect op %d", i)
		}
	case "circle":
		if len(op.Points) > 0 || len(op.Segments) > 0 || op.Text != "" || op.W != 0 || op.H != 0 || op.RX != 0 || op.RY != 0 || op.ArrowEnd || op.FillRule != "" || op.Color != "" {
			return viewError(CodeValidation, "Unexpected fields on circle op %d", i)
		}
	case "ellipse":
		if len(op.Points) > 0 || len(op.Segments) > 0 || op.Text != "" || op.W != 0 || op.H != 0 || op.R != 0 || op.ArrowEnd || op.FillRule != "" || op.Color != "" {
			return viewError(CodeValidation, "Unexpected fields on ellipse op %d", i)
		}
	case "line", "polyline":
		if len(op.Segments) > 0 || op.Text != "" || op.Fill != "" || op.W != 0 || op.H != 0 || op.R != 0 || op.RX != 0 || op.RY != 0 || op.FillRule != "" || op.Color != "" {
			return viewError(CodeValidation, "Unexpected fields on %s op %d", op.Kind, i)
		}
	case "path":
		if len(op.Points) > 0 || op.Text != "" || op.W != 0 || op.H != 0 || op.R != 0 || op.RX != 0 || op.RY != 0 || op.ArrowEnd || op.Color != "" {
			return viewError(CodeValidation, "Unexpected fields on path op %d", i)
		}
	case "text":
		if len(op.Points) > 0 || len(op.Segments) > 0 || op.Fill != "" || op.Stroke != "" || op.StrokeWidth != 0 || op.Dashed || op.ArrowEnd || op.FillRule != "" {
			return viewError(CodeValidation, "Unexpected fields on text op %d", i)
		}
	case "clipPush":
		if len(op.Points) > 0 || len(op.Segments) > 0 || op.Text != "" || op.Fill != "" || op.Stroke != "" || op.Color != "" || op.Dashed || op.ArrowEnd {
			return viewError(CodeValidation, "Unexpected fields on clipPush op %d", i)
		}
	case "clipPop":
		if op.X != 0 || op.Y != 0 || op.W != 0 || op.H != 0 || op.Radius != 0 || len(op.Points) > 0 || len(op.Segments) > 0 || op.Text != "" || op.Fill != "" || op.Stroke != "" || op.Color != "" {
			return viewError(CodeValidation, "Unexpected fields on clipPop op %d", i)
		}
	}
	return nil
}

func isCanvasOpEvent(typ string) bool {
	return strings.HasPrefix(typ, "canvas.")
}
