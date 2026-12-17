package godeplugin

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"regexp"
	"slices"
	"sync"
)

// Snapshot is random-access, read-only and valid through Session.Close.
// The SDK verifies the complete byte count and digest before calling Open.
type Snapshot interface {
	io.ReaderAt
	Size() int64
	SHA256() string
}

// Provider creates one shared model for all views of an editor session.
// Open should return an initial state with revision zero and a stable StateID.
// Independent sessions may open and run concurrently.
type Provider interface {
	Open(context.Context, OpenRequest, Snapshot) (Session, State, error)
}

// Session owns model and view state. The SDK serializes callbacks except
// for concurrent reads via the optional DataProvider interface.
// Event must either apply the whole operation and return its new state, or
// leave the model unchanged on error, including cancellation. Increment
// Revision exactly once for each change, including undo and redo.
type Session interface {
	View(context.Context, ViewRequest) (ViewResult, error)
	Event(context.Context, EventRequest) (EventResult, error)
	Close(context.Context) error
}

// ViewDetacher optionally releases per-view resources as a split closes.
// Session.Close must release any remaining resources on disconnect.
type ViewDetacher interface {
	Detach(context.Context, DetachRequest) error
}

// FileWriter is required for edit mode. Serialize writes the complete document
// without retaining dst or mutating the model. The host owns the disk commit.
type FileWriter interface {
	Serialize(ctx context.Context, revision uint64, dst io.Writer) error
}

var editorID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)

type editorRegistry struct {
	mu                  sync.Mutex
	started, negotiated bool
	grid                bool
	caps                []string
	providers           map[string]editorRegistration
	sessions            map[string]*editorSession
	released            []string
}

type editorRegistration struct {
	provider Provider
	options  SurfaceOptions
}

// gate serializes mutations, query admission, loading and save transactions.
// statusMu protects only small value snapshots so status never has to wait
// for a slow or canceled callback to finish.
type editorSession struct {
	gate           chan struct{}
	closed         bool
	open           OpenRequest
	provider       Provider
	grid           bool
	caps           []string
	renderCaps     []string
	effects        []effectReceipt
	source         *editorBytes
	received       []sourceRange
	initial        State
	model          Session
	views          map[string]ViewResult
	canvasVersions map[string]map[string]uint64
	bitmapSeqs     map[string]map[string]uint64
	shmBuffers     map[string]*shmClientBuffer
	queries        []surfaceRead
	output         *saveOutput
	finished       []FinishSaveRequest

	statusMu sync.Mutex
	state    State
	pending  map[string]*editorOperation
	recent   []*editorOperation
}

type editorOperation struct {
	id     string
	digest [32]byte
	done   chan struct{}
	result EventResult
	err    *RPCError
}

type saveOutput struct {
	request PrepareSaveRequest
	info    PrepareSaveResult
	data    *editorBytes
}

type editorBytes struct {
	file          *os.File
	removeOnClose bool
	hash          hash.Hash
	size          int64
	err           error
}

type sourceRange struct {
	offset, end int64
}

// RegisterEditor binds a local manifest editor ID before Serve. A v1 handler
// remains usable when the host does not offer all three editor capabilities.
func (s *Server) RegisterEditor(id string, provider Provider) error {
	return s.RegisterSurface(id, provider, SurfaceOptions{Native: true})
}

// RegisterGridEditor opts this editor into ui.grid/1 when the host offers
// it. Sessions returning a grid must implement DataProvider.
func (s *Server) RegisterGridEditor(id string, provider Provider) error {
	return s.RegisterSurface(id, provider, SurfaceOptions{Native: true, Grid: true})
}

func (s *Server) RegisterPanel(id string, provider Provider) error {
	return s.RegisterSurface(id, provider, SurfaceOptions{Panel: true, Native: true})
}

func (s *Server) RegisterSurface(id string, provider Provider, opt SurfaceOptions) error {
	if !editorID.MatchString(id) || provider == nil || !opt.Native && !opt.WebView ||
		(opt.Grid || opt.Widgets || opt.Canvas || opt.Bitmap || opt.BitmapSHM) && !opt.Native ||
		opt.BitmapSHM && !opt.Bitmap {
		return fmt.Errorf("invalid editor registration %q", id)
	}
	r := &s.editors
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return errors.New("register editors before serving")
	}
	if r.providers == nil {
		r.providers = make(map[string]editorRegistration)
	}
	if _, exists := r.providers[id]; exists {
		return fmt.Errorf("editor %q already registered", id)
	}
	r.providers[id] = editorRegistration{provider: provider, options: opt}
	return nil
}

func (r *editorRegistry) initialize(p InitParams, result *InitResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = true
	r.negotiated, r.grid, r.caps = false, false, nil
	result.SurfaceProviders = nil
	result.Capabilities = slices.DeleteFunc(slices.Clone(result.Capabilities), func(c string) bool { return c == CapabilityProviders })
	if len(r.providers) == 0 {
		// Keep an existing handler's custom handshake intact. Without a
		// registration the SDK still refuses every surface request.
		result.Capabilities = slices.DeleteFunc(slices.Clone(result.Capabilities), func(c string) bool {
			switch c {
			case CapabilityGrid, CapabilityWidgets, CapabilityCanvas, CapabilityBitmap, CapabilityBitmapSHM:
				return true
			}
			return false
		})
		return
	}
	// Renderer capabilities belong to registered providers. An unrelated
	// handler must not opt a file editor into a page, grid, canvas or bitmap.
	result.Capabilities = slices.DeleteFunc(slices.Clone(result.Capabilities), func(c string) bool {
		switch c {
		case CapabilitySurface, CapabilityEditor, CapabilityPanel, CapabilityNative, CapabilityGrid,
			CapabilityWidgets, CapabilityCanvas, CapabilityBitmap, CapabilityBitmapSHM, CapabilityWebView:
			return true
		}
		return false
	})
	if p.ProtocolVersion != ProtocolVersion || result.ProtocolVersion != ProtocolVersion || !slices.Contains(p.HostCapabilities, CapabilitySurface) {
		return
	}
	hasProviders := slices.Contains(p.HostCapabilities, CapabilityProviders)
	if hasProviders {
		result.SurfaceProviders = make(map[string]SurfaceOptions, len(r.providers))
		for id, reg := range r.providers {
			result.SurfaceProviders[id] = reg.options
		}
		result.Capabilities = append(result.Capabilities, CapabilityProviders)
	}
	for _, reg := range r.providers {
		kind := CapabilityEditor
		if reg.options.Panel {
			kind = CapabilityPanel
		}
		if !slices.Contains(p.HostCapabilities, kind) {
			continue
		}
		native := reg.options.Native && slices.Contains(p.HostCapabilities, CapabilityNative)
		web := reg.options.WebView && slices.Contains(p.HostCapabilities, CapabilityWebView)
		if !native && !web {
			continue
		}
		result.Capabilities = append(result.Capabilities, CapabilitySurface, kind)
		r.negotiated = true
		if native {
			result.Capabilities = append(result.Capabilities, CapabilityNative)
			if reg.options.Grid && slices.Contains(p.HostCapabilities, CapabilityGrid) {
				r.grid = true
				result.Capabilities = append(result.Capabilities, CapabilityGrid)
			}
			// New rendering capabilities require surface.providers/1 so the host
			// can scope them per provider without leaking across mixed plugins.
			if hasProviders {
				if reg.options.Widgets && slices.Contains(p.HostCapabilities, CapabilityWidgets) {
					result.Capabilities = append(result.Capabilities, CapabilityWidgets)
				}
				if reg.options.Canvas && slices.Contains(p.HostCapabilities, CapabilityCanvas) {
					result.Capabilities = append(result.Capabilities, CapabilityCanvas)
				}
				if reg.options.Bitmap && slices.Contains(p.HostCapabilities, CapabilityBitmap) {
					result.Capabilities = append(result.Capabilities, CapabilityBitmap)
					if reg.options.BitmapSHM && slices.Contains(p.HostCapabilities, CapabilityBitmapSHM) {
						result.Capabilities = append(result.Capabilities, CapabilityBitmapSHM)
					}
				}
			}
		}
		if web {
			result.Capabilities = append(result.Capabilities, CapabilityWebView)
		}
	}
	slices.Sort(result.Capabilities)
	result.Capabilities = slices.Compact(result.Capabilities)
	r.caps = NegotiateCapabilities(p.HostCapabilities, result.Capabilities)
}
