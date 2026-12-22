package godeplugin

import (
	"encoding/json"
	"slices"
)

// The surface and editor capabilities extend the v1 handshake without
// changing the legacy Handler interface or document/open.
const (
	MethodSurfaceOpen         = "surface/open"
	MethodSurfaceLoad         = "surface/load"
	MethodSurfaceView         = "surface/view"
	MethodSurfaceEvent        = "surface/event"
	MethodSurfaceStatus       = "surface/status"
	MethodSurfacePrepareSave  = "surface/prepareSave"
	MethodSurfaceReadOutput   = "surface/readOutput"
	MethodSurfaceFinishSave   = "surface/finishSave"
	MethodSurfaceDetach       = "surface/detach"
	MethodSurfaceClose        = "surface/close"
	MethodSurfaceEffectResult = "surface/effectResult"
	MethodSurfaceInvalidate   = "surface/invalidate"
	MethodSurfaceCanvas       = "surface/canvas"
	MethodSurfaceBitmapRender = "surface/bitmapRender"
	MethodSurfaceBitmapAttach = "surface/bitmapAttach"
	MethodSurfaceBitmapDetach = "surface/bitmapDetach"
	MethodSubscriptions       = "plugin/subscriptions"
	MethodWorkspaceEvent      = "workspace/event"
	MethodCancelRequest       = "$/cancelRequest"

	MaxChunkBytes      = 512 << 10
	MaxDocumentBytes   = 64 << 20
	MaxViewBytes       = 1 << 20
	MaxCanvasBytes     = 4 << 20
	MaxBitmapJSONBytes = 4 << 20
	MaxViewNodes       = 2000
	MaxViewDepth       = 32
)

const (
	CodeUnsupported = -32040
	CodeStale       = -32041
	CodeForbidden   = -32042
	CodeValidation  = -32043
	CodeLimit       = -32044
	CodeExpired     = -32045
	CodeLossy       = -32046
	CodeCanceled    = -32047
	CodeConflict    = -32048
	CodeBusy        = -32049 // Retry the same grid query later without splitting the range.
)

// State identifies a history position independently of the monotonically
// increasing revision. Undo can return to the last saved StateID.
type State struct {
	Revision uint64 `json:"revision"`
	StateID  string `json:"stateId"`
	CanUndo  bool   `json:"canUndo"`
	CanRedo  bool   `json:"canRedo"`
}

type Source struct {
	DocumentID string `json:"documentId"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}

// CapabilityList is used via optional pointer on OpenRequest so OpenRequest
// remains comparable for existing Go SDK consumers.
type CapabilityList []string

type OpenRequest struct {
	SessionID          string          `json:"sessionId"`
	ProviderID         string          `json:"providerId"`
	Mode               string          `json:"mode"`
	Renderer           string          `json:"renderer"`
	RenderCapabilities *CapabilityList `json:"renderCapabilities,omitempty"`
	Source             *Source         `json:"source,omitempty"`
}

func (r OpenRequest) EffectiveRenderCapabilities() []string {
	if r.RenderCapabilities == nil {
		return nil
	}
	return slices.Clone(*r.RenderCapabilities)
}

type OpenResult struct {
	Status string `json:"status"`
	*State        // Panels are ready immediately. Document state follows the last chunk.
}

type LoadRequest struct {
	SessionID string `json:"sessionId"`
	Offset    int64  `json:"offset"`
	Data      []byte `json:"data"`
	Last      bool   `json:"last"`
}

type LoadResult struct {
	NextOffset int64  `json:"nextOffset"`
	Status     string `json:"status"`
	State
}

type ViewRequest struct {
	SessionID string `json:"sessionId"`
	ViewID    string `json:"viewId"`
	Revision  uint64 `json:"revision"`
}

type Option struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type NodeProps struct {
	Data          json.RawMessage `json:"data,omitempty"` // Only on the single root of a webview.
	Text          string          `json:"text,omitempty"`
	Label         string          `json:"label,omitempty"`
	Tone          string          `json:"tone,omitempty"`
	Value         any             `json:"value,omitempty"`
	Options       []Option        `json:"options,omitempty"`
	Items         []Option        `json:"items,omitempty"`
	Selected      string          `json:"selected,omitempty"`
	Closable      bool            `json:"closable,omitempty"`
	Disabled      bool            `json:"disabled,omitempty"`
	ReadOnly      bool            `json:"readOnly,omitempty"`
	Gap           float32         `json:"gap,omitempty"`
	Padding       float32         `json:"padding,omitempty"`
	Grow          float32         `json:"grow,omitempty"`
	Placeholder   string          `json:"placeholder,omitempty"`
	Editable      bool            `json:"editable,omitempty"`
	SortColumn    string          `json:"sortColumn,omitempty"`
	SortDirection string          `json:"sortDirection,omitempty"`
	Filter        string          `json:"filter,omitempty"`

	// Extended native widget properties (ui.widgets/1)
	Card     *CardProps     `json:"card,omitempty"`
	Divider  *DividerProps  `json:"divider,omitempty"`
	Progress *ProgressProps `json:"progress,omitempty"`
	Markdown *MarkdownProps `json:"markdown,omitempty"`
	Image    *ImageProps    `json:"image,omitempty"`
	Split    *SplitProps    `json:"split,omitempty"`
	List     *ListProps     `json:"list,omitempty"`
	Tree     *TreeProps     `json:"tree,omitempty"`
	Canvas   *CanvasProps   `json:"canvas,omitempty"`
	Bitmap   *BitmapProps   `json:"bitmap,omitempty"`
}

type Node struct {
	ID       string    `json:"id"`
	Type     string    `json:"type"`
	Props    NodeProps `json:"props"`
	Children []Node    `json:"children,omitempty"`
	Events   []string  `json:"events,omitempty"`
}

type ViewResult struct {
	Revision    uint64 `json:"revision"`
	ViewVersion uint64 `json:"viewVersion"`
	Root        *Node  `json:"root"`
}

type EventRequest struct {
	SessionID    string          `json:"sessionId"`
	ViewID       string          `json:"viewId"`
	OpID         string          `json:"opId"`
	BaseRevision uint64          `json:"baseRevision"`
	ViewVersion  uint64          `json:"viewVersion"`
	Type         string          `json:"type"`
	NodeID       string          `json:"nodeId,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
}

type EventResult struct {
	State
	Effects     *EffectList `json:"effects,omitempty"`
	OpID        string      `json:"opId"`
	Refresh     string      `json:"refresh"`
	ViewVersion uint64      `json:"viewVersion,omitempty"`
}

type StatusRequest struct {
	SessionID string `json:"sessionId"`
	OpID      string `json:"opId,omitempty"`
}

type StatusResult struct {
	State
	Operation string `json:"operation,omitempty"`
}

type PrepareSaveRequest struct {
	SessionID string `json:"sessionId"`
	SaveID    string `json:"saveId"`
	Revision  uint64 `json:"revision"`
	Purpose   string `json:"purpose"`
}

type PrepareSaveResult struct {
	SaveID   string `json:"saveId"`
	Revision uint64 `json:"revision"`
	StateID  string `json:"stateId"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

type ReadOutputRequest struct {
	SessionID string `json:"sessionId"`
	SaveID    string `json:"saveId"`
	Offset    int64  `json:"offset"`
	Length    int    `json:"length"`
}

type ReadOutputResult struct {
	Offset int64  `json:"offset"`
	Data   []byte `json:"data"`
	EOF    bool   `json:"eof"`
}

type FinishSaveRequest struct {
	SessionID string `json:"sessionId"`
	SaveID    string `json:"saveId"`
	Outcome   string `json:"outcome"`
	SHA256    string `json:"sha256,omitempty"`
}

type DetachRequest struct {
	SessionID string `json:"sessionId"`
	ViewID    string `json:"viewId"`
}

type CloseRequest struct {
	SessionID string `json:"sessionId"`
	Reason    string `json:"reason"`
}

type OKResult struct {
	OK bool `json:"ok"`
}
