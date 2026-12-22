package godeplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	MaxWebMessageBytes = 64 << 10
	MaxEffectBytes     = 64 << 10
	MaxEffects         = 4
)

type ActionContext struct {
	ProviderID string `json:"providerId"`
	SessionID  string `json:"sessionId,omitempty"`
	ViewID     string `json:"viewId,omitempty"`
	DocumentID string `json:"documentId,omitempty"`
}

type SurfaceTarget struct {
	ProviderID string `json:"providerId"`
}

// SurfaceOptions opts a single provider into specific renderers. A panel
// receives nil Snapshot and cannot participate in file save transactions.
type SurfaceOptions struct {
	Panel     bool `json:"panel,omitempty"`
	Native    bool `json:"native,omitempty"`
	Grid      bool `json:"grid,omitempty"`
	Widgets   bool `json:"widgets,omitempty"`
	Canvas    bool `json:"canvas,omitempty"`
	Bitmap    bool `json:"bitmap,omitempty"`
	BitmapSHM bool `json:"bitmapShm,omitempty"`
	WebView   bool `json:"webview,omitempty"`
}

const CapabilityProviders = "surface.providers/1"

func validJSONObject(data json.RawMessage, limit int) bool {
	if len(data) > limit || !utf8.Valid(data) {
		return false
	}
	v := bytes.TrimSpace(data)
	return len(v) > 1 && v[0] == '{' && json.Valid(v)
}

// ValidateSurfaceView never treats a webview node inside a native tree as
// an instruction to construct a browser. The renderer was chosen at open.
func ValidateSurfaceView(v ViewResult, renderer string) error {
	return ValidateSurfaceViewWithCapabilities(v, renderer, nil)
}

// ValidateSurfaceViewWithCapabilities validates a surface view against the
// negotiated render capabilities for the active session. When renderCaps is
// nil, legacy native validation (ui.native/1 + ui.grid/1) applies.
func ValidateSurfaceViewWithCapabilities(v ViewResult, renderer string, renderCaps []string) error {
	if renderer == "native" {
		if renderCaps == nil {
			return ValidateView(v)
		}
		return ValidateViewWithCapabilities(v, renderCaps)
	}
	n := v.Root
	if renderer != "webview" || n == nil || n.Type != "webview" || !ValidSurfaceID(n.ID) || len(n.Children) != 0 ||
		v.ViewVersion == 0 || v.ViewVersion > 1<<53-1 || v.Revision > 1<<53-1 || !validJSONObject(n.Props.Data, MaxViewBytes) ||
		len(n.Events) > 1 || len(n.Events) == 1 && n.Events[0] != "message" {
		return viewError(CodeValidation, "Invalid webview state or message declaration")
	}
	props := n.Props
	props.Data = nil
	if raw, err := json.Marshal(props); err != nil || string(raw) != "{}" {
		return viewError(CodeValidation, "Unexpected webview properties")
	}
	if raw, err := json.Marshal(v); err != nil || len(raw) > MaxViewBytes {
		return viewError(CodeLimit, "Webview exceeds 1 MiB")
	}
	return nil
}

// Optional pointer keeps results comparable for existing SDK users.
type EffectList []Effect

func (r EventResult) RequestedEffects() []Effect {
	if r.Effects == nil {
		return nil
	}
	return *r.Effects
}

// Effects are requests for a host decision, not RPC methods exposed to a page.
// Only the immediate result of a native user activation can request one.
type Effect struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Mode        string   `json:"mode,omitempty"`
	Extensions  []string `json:"extensions,omitempty"`
	RootID      string   `json:"rootId,omitempty"`
	Path        string   `json:"path,omitempty"`
	Cursor      string   `json:"cursor,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Key         string   `json:"key,omitempty"`
	Value       string   `json:"value,omitempty"`
	ActionID    string   `json:"actionId,omitempty"`
	Payload     string   `json:"payload,omitempty"`
	DocumentURI string   `json:"documentUri,omitempty"`
}

type EffectResult struct {
	SessionID string          `json:"sessionId"`
	ViewID    string          `json:"viewId"`
	OpID      string          `json:"opId"`
	EffectID  string          `json:"effectId"`
	Status    string          `json:"status"`
	Result    json.RawMessage `json:"result,omitempty"`
}

type WorkspaceEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // root, directory, file
	Size int64  `json:"size,omitempty"`
}

type WorkspaceList struct {
	Entries []WorkspaceEntry `json:"entries"`
	Next    string           `json:"next,omitempty"`
}

type EffectReceiver interface {
	// EffectResult must not change the document revision. The host re-reads
	// the view on acknowledgement. The protocol accepts no chained effects.
	EffectResult(context.Context, EffectResult) error
}

var effectSuffix = regexp.MustCompile(`^\.[a-z0-9][a-z0-9_+-]*(\.[a-z0-9][a-z0-9_+-]*)*$`)

func (e Effect) Capability() string {
	switch e.Type {
	case "workspace.list":
		return CapabilityWorkspaceList
	case "workspace.pick":
		return CapabilityWorkspacePick
	case "storage.get", "storage.set", "storage.delete":
		return CapabilityStorage
	case "plugin.action":
		return CapabilityAction
	}
	return ""
}

func ValidateEffects(event EventRequest, effects []Effect, caps []string) error {
	return ValidateEffectsForTree(nil, event, effects, caps)
}

// ValidateEffectsForTree verifies that host effects originate exclusively from
// a native button activation (when root is provided) and use negotiated caps.
func ValidateEffectsForTree(root *Node, event EventRequest, effects []Effect, caps []string) error {
	if len(effects) == 0 {
		return nil
	}
	if event.Type != "activate" || event.NodeID == "" || len(effects) > MaxEffects {
		return viewError(CodeForbidden, "Effects require a native activation")
	}
	if root != nil {
		target := findControl(root, event.NodeID)
		if target == nil || target.Type != "button" {
			return viewError(CodeForbidden, "Effects require a native button activation")
		}
	}
	b, err := json.Marshal(effects)
	if err != nil || len(b) > MaxEffectBytes {
		return viewError(CodeLimit, "Effects too large")
	}
	seen := make(map[string]bool)
	for _, e := range effects {
		if e.Capability() == "" || !slices.Contains(caps, e.Capability()) {
			return viewError(CodeUnsupported, "Effect capability unavailable")
		}
		if !editorID.MatchString(e.ID) || seen[e.ID] {
			return viewError(CodeValidation, "Invalid or duplicate effect ID")
		}
		seen[e.ID] = true
		if e.Type == "workspace.pick" && len(effects) != 1 {
			return viewError(CodeValidation, "A picker must be the only request")
		}
		if err := e.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks a single effect's shape without claiming a user gesture.
// A host must also validate the originating event, scope, grant and lifetime.
func (e Effect) Validate() error {
	if !editorID.MatchString(e.ID) || e.Capability() == "" {
		return viewError(CodeValidation, "Invalid effect")
	}
	workspace := e.RootID != "" || e.Path != "" || e.Cursor != "" || e.Limit != 0
	pick := e.Mode != "" || len(e.Extensions) > 0
	storage := e.Key != "" || e.Value != ""
	action := e.ActionID != "" || e.Payload != "" || e.DocumentURI != ""
	switch e.Type {
	case "workspace.list":
		if pick || storage || action || e.Limit < 0 || e.Limit > 100 || len(e.Path) > 1024 || strings.ContainsAny(e.Path, "\\:\x00") || e.RootID == "" && e.Path != "" ||
			e.RootID != "" && !ValidSurfaceID(e.RootID) || e.Cursor != "" && !ValidSurfaceID(e.Cursor) {
			return viewError(CodeValidation, "Invalid workspace list")
		}
		if e.Path != "" {
			for _, part := range strings.Split(e.Path, "/") {
				if !ValidSurfaceID(part) || part == "." || part == ".." {
					return viewError(CodeValidation, "Invalid workspace path")
				}
			}
		}
	case "workspace.pick":
		if workspace || storage || action || e.Mode != "read" || len(e.Extensions) == 0 || len(e.Extensions) > 16 {
			return viewError(CodeValidation, "Only read-only selection is supported")
		}
		for _, ext := range e.Extensions {
			if len(ext) > 64 || !effectSuffix.MatchString(ext) {
				return viewError(CodeValidation, "Invalid file extension")
			}
		}
	case "plugin.action":
		hasControl := func(s string) bool {
			for _, r := range s {
				if r < 0x20 || r == 0x7f {
					return true
				}
			}
			return false
		}
		trimmedAction := strings.TrimSpace(e.ActionID)
		if pick || workspace || storage || trimmedAction == "" || trimmedAction != e.ActionID || len(e.ActionID) > 128 ||
			hasControl(e.ActionID) || hasControl(e.DocumentURI) ||
			!utf8.ValidString(e.ActionID) || !utf8.ValidString(e.Payload) || !utf8.ValidString(e.DocumentURI) ||
			len(e.Payload) > 4096 || len(e.DocumentURI) > 1024 {
			return viewError(CodeValidation, "Invalid plugin action request")
		}
	default:
		if pick || workspace || action || !editorID.MatchString(e.Key) || len(e.Value) > 8192 || e.Type != "storage.set" && e.Value != "" {
			return viewError(CodeValidation, "Invalid storage request")
		}
	}
	return nil
}

func (r EffectResult) Valid() bool {
	if !ValidSurfaceID(r.SessionID) || !ValidSurfaceID(r.ViewID) || !ValidSurfaceID(r.OpID) || !editorID.MatchString(r.EffectID) {
		return false
	}
	switch r.Status {
	case "ok":
		return len(r.Result) == 0 || validJSONObject(r.Result, MaxEffectBytes)
	case "denied", "cancelled", "failed":
		return len(r.Result) == 0
	}
	return false
}

type effectKey struct{ view, op, id string }
type effectReceipt struct {
	key    effectKey
	digest [32]byte
	done   bool
}

func (s *editorSession) completeEffect(ctx context.Context, res EffectResult) (OKResult, error) {
	if !res.Valid() {
		return OKResult{}, viewError(CodeValidation, "Invalid effect result")
	}
	if _, ok := s.views[res.ViewID]; !ok {
		return OKResult{}, viewError(CodeExpired, "View closed")
	}
	key := effectKey{res.ViewID, res.OpID, res.EffectID}
	for i := range s.effects {
		entry := &s.effects[i]
		if entry.key != key {
			continue
		}
		data, _ := json.Marshal(res)
		digest := sha256.Sum256(data)
		if entry.done {
			if entry.digest != digest {
				return OKResult{}, viewError(CodeConflict, "Effect result changed on replay")
			}
			return OKResult{OK: true}, nil
		}
		if err := s.model.(EffectReceiver).EffectResult(ctx, res); err != nil {
			return OKResult{}, err
		}
		entry.digest, entry.done = digest, true
		return OKResult{OK: true}, nil
	}
	return OKResult{}, viewError(CodeExpired, "Unknown or expired effect")
}
