package godeplugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Handler is implemented by out-of-process Go plugins built with pkg/godeplugin.
type Handler interface {
	Initialize(ctx context.Context, params InitParams) (InitResult, error)
	ConfigChanged(ctx context.Context, params ConfigChangedParams) error
	Shutdown(ctx context.Context) error
	TestConnection(ctx context.Context) (TestConnectionResult, error)
	QueryView(ctx context.Context, params ViewQueryParams) (ViewQueryResult, error)
	OpenDocument(ctx context.Context, params DocumentOpenParams) (DocumentView, error)
	ResolveAsset(ctx context.Context, params AssetResolveParams) (AssetResolveResult, error)
	ExecuteAction(ctx context.Context, params ActionExecuteParams) (ActionExecuteResult, error)
	ListMCPTools(ctx context.Context) ([]MCPToolDef, error)
	CallMCPTool(ctx context.Context, params MCPToolCallParams) (MCPToolCallResult, error)
}

// BaseHandler provides default no-op / unsupported implementations so plugins
// only need to override the capabilities they actually contribute.
type BaseHandler struct{}

func (BaseHandler) Initialize(context.Context, InitParams) (InitResult, error) {
	return InitResult{ProtocolVersion: ProtocolVersion}, nil
}
func (BaseHandler) ConfigChanged(context.Context, ConfigChangedParams) error { return nil }
func (BaseHandler) Shutdown(context.Context) error                           { return nil }
func (BaseHandler) TestConnection(context.Context) (TestConnectionResult, error) {
	return TestConnectionResult{OK: true, Message: "ok"}, nil
}
func (BaseHandler) QueryView(context.Context, ViewQueryParams) (ViewQueryResult, error) {
	return ViewQueryResult{}, nil
}
func (BaseHandler) OpenDocument(context.Context, DocumentOpenParams) (DocumentView, error) {
	return DocumentView{}, errors.New("document/open not supported by this plugin")
}
func (BaseHandler) ResolveAsset(context.Context, AssetResolveParams) (AssetResolveResult, error) {
	return AssetResolveResult{}, errors.New("asset/resolve not supported by this plugin")
}
func (BaseHandler) ExecuteAction(context.Context, ActionExecuteParams) (ActionExecuteResult, error) {
	return ActionExecuteResult{}, nil
}
func (BaseHandler) ListMCPTools(context.Context) ([]MCPToolDef, error) { return nil, nil }
func (BaseHandler) CallMCPTool(context.Context, MCPToolCallParams) (MCPToolCallResult, error) {
	return MCPToolCallResult{IsError: true, Content: []MCPContentBlock{{Type: "text", Text: "tool not found"}}}, nil
}

// Server serves a Handler over a JSON-RPC 2.0 framed stream (stdin/stdout by default).
type Server struct {
	handler Handler
	wmu     sync.Mutex
	w       io.Writer
	editors editorRegistry
}

// ServerAware may be implemented by a Handler that needs to push host
// notifications (such as host/notify or host/persistState) back to Gode.
type ServerAware interface {
	SetServer(s *Server)
}

// NewServer constructs a JSON-RPC plugin server bound to w.
func NewServer(w io.Writer, handler Handler) *Server {
	s := &Server{handler: handler, w: w}
	if sa, ok := handler.(ServerAware); ok {
		sa.SetServer(s)
	}
	return s
}

// ServeStdio serves handler over os.Stdin / os.Stdout until EOF, ctx cancel, or plugin/shutdown.
func ServeStdio(ctx context.Context, handler Handler) error {
	return NewServer(os.Stdout, handler).Serve(ctx, os.Stdin)
}

// Notify sends a host/notify JSON-RPC notification back to Gode.
func (s *Server) Notify(level, message string) error {
	raw, err := json.Marshal(HostNotifyParams{Level: level, Message: message})
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteMessage(s.w, RPCMessage{
		JSONRPC: "2.0",
		Method:  MethodHostNotify,
		Params:  raw,
	})
}

// PersistState asks Gode to persist config/secrets for this plugin (e.g., rotated OAuth tokens).
func (s *Server) PersistState(params HostPersistStateParams) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteMessage(s.w, RPCMessage{
		JSONRPC: "2.0",
		Method:  MethodHostPersistState,
		Params:  raw,
	})
}

// Serve runs the JSON-RPC read/dispatch loop on r. Requests are handled
// concurrently (except shutdown) so slow network calls do not block other views.
// With registered editors, canceling ctx closes a closable input to interrupt
// a blocked read and release all outstanding snapshots and models.
func (s *Server) Serve(ctx context.Context, r io.Reader) error {
	s.editors.mu.Lock()
	s.editors.started = true
	hasEditors := len(s.editors.providers) != 0
	s.editors.mu.Unlock()
	if closer, ok := r.(io.Closer); ok && hasEditors {
		stopClose := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stopClose()
	}
	reqCtx, cancelReqs := context.WithCancel(ctx)

	br := bufio.NewReaderSize(r, 64*1024)
	var wg sync.WaitGroup
	var notices chan RPCMessage
	if handler, ok := s.handler.(EventHandler); ok && hasEditors {
		notices = make(chan RPCMessage, MaxEventQueue)
		wg.Add(1)
		go func() {
			defer wg.Done()
			var receiver eventReceiver
			for {
				select {
				case <-reqCtx.Done():
					return
				case msg := <-notices:
					receiver.dispatch(reqCtx, s, handler, msg)
				}
			}
		}()
	}
	stop := sync.OnceFunc(func() {
		cancelReqs()
		wg.Wait()
		s.editors.shutdown(ctx)
	})
	defer stop()
	var requests sync.Mutex
	active := make(map[string]context.CancelFunc)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		raw, err := ReadMessage(br)
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		var req RPCMessage
		if err := json.Unmarshal(raw, &req); err != nil {
			_ = s.writeResponse(nil, nil, &RPCError{Code: CodeParseError, Message: err.Error()})
			continue
		}
		if req.Method == MethodShutdown {
			stop()
			err := s.handler.Shutdown(ctx)
			if len(req.ID) > 0 {
				if err != nil {
					_ = s.writeResponse(req.ID, nil, &RPCError{Code: CodeInternalError, Message: err.Error()})
				} else {
					_ = s.writeResponse(req.ID, map[string]bool{"ok": true}, nil)
				}
			}
			return nil
		}

		if req.Method == MethodCancelRequest {
			var p struct {
				ID json.RawMessage `json:"id"`
			}
			if len(req.ID) == 0 && json.Unmarshal(req.Params, &p) == nil {
				requests.Lock()
				cancel := active[string(p.ID)]
				requests.Unlock()
				if cancel != nil {
					cancel()
				}
			}
			continue
		}

		if req.Method == MethodSubscriptions || req.Method == MethodWorkspaceEvent {
			if len(req.ID) == 0 && notices != nil && len(req.Params) <= MaxEffectBytes && s.hasEvents() {
				// Never let a slow optional callback block the reader or save
				// replies. A sequence gap on the next delivery requests resync.
				select {
				case notices <- req:
				default:
					if req.Method == MethodSubscriptions {
						// A new subscription snapshot supersedes all queued hints.
						for len(notices) > 0 {
							select {
							case <-notices:
							default:
							}
						}
						notices <- req
					}
				}
			}
			continue
		}
		surface := strings.HasPrefix(req.Method, "surface/")
		if surface && (len(req.ID) == 0 || string(req.ID) == "null") {
			// A notification must never be able to mutate a session.
			continue
		}
		id := string(req.ID)
		callCtx, cancel := context.WithCancel(reqCtx)
		if id != "" {
			requests.Lock()
			// Reserve capacity for status, cleanup and save confirmation.
			limit := 64
			switch req.Method {
			case MethodSurfaceStatus, MethodSurfaceFinishSave, MethodSurfaceClose:
				limit += 8
			}
			duplicate, busy := active[id] != nil, surface && len(active) >= limit
			if !duplicate && !busy {
				active[id] = cancel
			}
			requests.Unlock()
			if duplicate || busy {
				cancel()
				if busy && !duplicate {
					code := CodeLimit
					if req.Method == MethodSurfaceQuery || req.Method == MethodSurfaceCanvas || req.Method == MethodSurfaceBitmapRender {
						code = CodeBusy
					}
					_ = s.writeResponse(req.ID, nil, &RPCError{Code: code, Message: "Too many outstanding editor requests"})
				}
				continue
			}
		}
		wg.Add(1)
		go func(m RPCMessage) {
			defer wg.Done()
			defer cancel()
			res, rpcErr := s.dispatch(callCtx, m.Method, m.Params)
			if len(m.ID) == 0 {
				return
			}
			_ = s.writeResponse(m.ID, res, rpcErr)
			requests.Lock()
			delete(active, id)
			requests.Unlock()
		}(req)
	}
}

func (s *Server) writeResponse(id json.RawMessage, result any, rpcErr *RPCError) error {
	msg := RPCMessage{
		JSONRPC: "2.0",
		ID:      id,
		Error:   rpcErr,
	}
	if rpcErr == nil {
		b, err := json.Marshal(result)
		if err != nil {
			msg.Error = &RPCError{Code: CodeInternalError, Message: err.Error()}
		} else {
			msg.Result = b
		}
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteMessage(s.w, msg)
}

func (s *Server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case MethodInitialize:
		var p InitParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		res, err := s.handler.Initialize(ctx, p)
		if err == nil {
			if _, ok := s.handler.(EventHandler); ok && slices.Contains(p.HostCapabilities, CapabilityEvents) {
				res.Capabilities = append(slices.Clone(res.Capabilities), CapabilityEvents)
			}
			s.editors.initialize(p, &res)
		}
		return wrapResult(res, err)
	case MethodConfigChanged:
		var p ConfigChangedParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		err := s.handler.ConfigChanged(ctx, p)
		return wrapResult(map[string]bool{"ok": true}, err)
	case MethodTestConn:
		res, err := s.handler.TestConnection(ctx)
		return wrapResult(res, err)
	case MethodViewQuery:
		var p ViewQueryParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		res, err := s.handler.QueryView(ctx, p)
		return wrapResult(res, err)
	case MethodDocumentOpen:
		var p DocumentOpenParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		res, err := s.handler.OpenDocument(ctx, p)
		return wrapResult(res, err)
	case MethodAssetResolve:
		var p AssetResolveParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		res, err := s.handler.ResolveAsset(ctx, p)
		return wrapResult(res, err)
	case MethodActionExecute:
		var p ActionExecuteParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		res, err := s.handler.ExecuteAction(ctx, p)
		return wrapResult(res, err)
	case MethodMCPListTools:
		tools, err := s.handler.ListMCPTools(ctx)
		return wrapResult(MCPListToolsResult{Tools: tools}, err)
	case MethodMCPCallTool:
		var p MCPToolCallParams
		if err := unmarshalParams(params, &p); err != nil {
			return nil, err
		}
		res, err := s.handler.CallMCPTool(ctx, p)
		return wrapResult(res, err)
	case MethodSurfaceOpen, MethodSurfaceLoad, MethodSurfaceView, MethodSurfaceQuery, MethodSurfaceCanvas,
		MethodSurfaceBitmapRender, MethodSurfaceBitmapAttach, MethodSurfaceBitmapDetach, MethodSurfaceEvent,
		MethodSurfaceStatus, MethodSurfacePrepareSave, MethodSurfaceReadOutput,
		MethodSurfaceFinishSave, MethodSurfaceDetach, MethodSurfaceClose, MethodSurfaceEffectResult:
		timeout := 30 * time.Second
		switch method {
		case MethodSurfaceView, MethodSurfaceQuery, MethodSurfaceCanvas, MethodSurfaceStatus, MethodSurfaceBitmapAttach, MethodSurfaceBitmapDetach:
			timeout = 3 * time.Second
		case MethodSurfaceBitmapRender, MethodSurfaceEvent, MethodSurfaceEffectResult:
			timeout = 5 * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return wrapResult(s.editors.dispatch(ctx, method, params))
	default:
		return nil, &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unknown method %q", method)}
	}
}

func unmarshalParams(raw json.RawMessage, dst any) *RPCError {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &RPCError{Code: CodeInvalidParams, Message: err.Error()}
	}
	return nil
}

func wrapResult(res any, err error) (any, *RPCError) {
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			return nil, rpcErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, &RPCError{Code: CodeCanceled, Message: err.Error()}
		}
		return nil, &RPCError{Code: CodeInternalError, Message: err.Error()}
	}
	return res, nil
}
