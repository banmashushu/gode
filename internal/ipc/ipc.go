package ipc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gode/internal/dap"
	"gode/internal/deps"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
)

// SocketPath returns a deterministic Unix domain socket path for a workspace root.
// On Unix systems it prefers /tmp to keep paths well below macOS's 104-byte sun_path limit.
func SocketPath(rootDir string) string {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		abs = rootDir
	}
	abs = filepath.Clean(abs)
	sum := sha256.Sum256([]byte(abs))
	dir := os.TempDir()
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		dir = "/tmp"
	}
	return filepath.Join(dir, fmt.Sprintf("gode-%s.sock", hex.EncodeToString(sum[:6])))
}

// RemoveStaleSocket removes only an abandoned Unix socket belonging to this
// identity; retain live listeners and unrelated files at the same path.
func RemoveStaleSocket(rootDir string) error {
	path := SocketPath(rootDir)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return err
	}
	conn, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return nil
	}
	if !errors.Is(err, socketConnectionRefused) {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	latest, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(info, latest) {
		return err
	}
	return os.Remove(path)
}

type rpcRequest struct {
	ReviewSource    string          `json:"review_source,omitempty"`
	StageCallerKey  string          `json:"stage_caller_key,omitempty"`
	ClientSessionID string          `json:"client_session_id,omitempty"`
	ConnEpoch       uint64          `json:"conn_epoch,omitempty"`
	Method          string          `json:"method"`
	Params          json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type ipcConnEpochCtxKey struct{}

func withIPCConnEpoch(ctx context.Context, epoch uint64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ipcConnEpochCtxKey{}, epoch)
}

func ipcConnEpochFromContext(ctx context.Context) uint64 {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(ipcConnEpochCtxKey{}).(uint64)
	return v
}

type ipcClientMeta struct {
	reviewSource    string
	stageCallerKey  string
	clientSessionID string
	connEpoch       uint64
}

type ipcClientMetaCtxKey struct{}

func withIPCClientMeta(ctx context.Context, meta ipcClientMeta) context.Context {
	return context.WithValue(ctx, ipcClientMetaCtxKey{}, meta)
}

func ipcClientMetaFromContext(ctx context.Context) ipcClientMeta {
	if ctx == nil {
		return ipcClientMeta{}
	}
	m, _ := ctx.Value(ipcClientMetaCtxKey{}).(ipcClientMeta)
	return m
}

type ipcServerStageHandle struct {
	callerKey       string
	reviewSource    string
	clientSessionID string
	connEpoch       uint64
	expiresAt       time.Time
	consumed        bool
}

type ipcServerSession struct {
	maxEpoch uint64
	revoked  *atomic.Bool
}

// Server exposes an engine.Service over a local Unix domain socket so external
// `gode --mcp` processes can attach directly to a running GUI instance.
type Server struct {
	cancel   context.CancelFunc
	closing  atomic.Bool
	sockPath string
	listener net.Listener
	httpSrv  *http.Server
	svc      engine.Service

	stageMu      sync.Mutex
	stageHandles map[string]*ipcServerStageHandle
	sessions     map[string]*ipcServerSession
}

// Listen starts an IPC server bound to the workspace's Unix socket.
func Listen(rootDir string, svc engine.Service) (*Server, error) {
	sock := SocketPath(rootDir)
	if err := RemoveStaleSocket(rootDir); err != nil {
		return nil, fmt.Errorf("check Unix socket %s: %w", sock, err)
	}

	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", sock, err)
	}
	_ = os.Chmod(sock, 0o600)

	s := &Server{
		sockPath:     sock,
		listener:     ln,
		svc:          svc,
		stageHandles: make(map[string]*ipcServerStageHandle),
		sessions:     make(map[string]*ipcServerSession),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/rpc", s.handleRPC)

	life, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	// A speculative dial can remain in StateNew without ever sending a
	// request. HTTP shutdown waits longer for these than our two-second
	// grace period. Close only unused connections on cancellation. Once a
	// request starts, its handler drains normally via BaseContext.
	var unused sync.Map // net.Conn -> stop function for the shutdown callback
	s.httpSrv = &http.Server{
		Handler:     mux,
		BaseContext: func(net.Listener) context.Context { return life },
		ConnState: func(c net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				unused.Store(c, context.AfterFunc(life, func() { _ = c.Close() }))
			case http.StateActive, http.StateClosed, http.StateHijacked:
				if stop, ok := unused.LoadAndDelete(c); ok {
					stop.(func() bool)()
				}
			}
		},
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// SocketPath returns the active socket path.
func (s *Server) SocketPath() string { return s.sockPath }

// StopAccepting releases the public workspace address immediately, while
// existing RPCs can still drain. A reopened window can then bind the same key.
func (s *Server) StopAccepting() { _ = s.listener.Close() }

// Close shuts down the IPC server and removes the socket file.
func (s *Server) Close() error {
	s.closing.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.cancel()
	err := s.httpSrv.Shutdown(ctx)
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return errors.Join(err, s.httpSrv.Close())
	}
	return nil // net.UnixListener removes its own socket on Close.
}

func (s *Server) handleRPC(w http.ResponseWriter, r *http.Request) {
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeRPC(w, nil, err)
		return
	}
	reqCtx := engine.WithReviewSource(r.Context(), req.ReviewSource)
	if req.StageCallerKey != "" {
		reqCtx = engine.WithGitStageCallerKey(reqCtx, req.StageCallerKey)
	}
	reqCtx = withIPCClientMeta(reqCtx, ipcClientMeta{
		reviewSource:    req.ReviewSource,
		stageCallerKey:  req.StageCallerKey,
		clientSessionID: req.ClientSessionID,
		connEpoch:       req.ConnEpoch,
	})
	res, err := s.dispatch(reqCtx, req.Method, req.Params)
	writeRPC(w, res, err)
}

func (s *Server) trackSessionEpochLocked(clientSessionID string, connEpoch uint64) (*atomic.Bool, error) {
	if clientSessionID == "" {
		return nil, nil
	}
	if s.sessions == nil {
		s.sessions = make(map[string]*ipcServerSession)
	}
	sess, ok := s.sessions[clientSessionID]
	if !ok {
		revoked := new(atomic.Bool)
		sess = &ipcServerSession{maxEpoch: connEpoch, revoked: revoked}
		s.sessions[clientSessionID] = sess
		return revoked, nil
	}
	if sess.revoked.Load() {
		return nil, fmt.Errorf("IPC client session %q has been revoked", clientSessionID)
	}
	if connEpoch < sess.maxEpoch {
		return nil, fmt.Errorf("stale IPC connection epoch %d (current %d)", connEpoch, sess.maxEpoch)
	}
	if connEpoch > sess.maxEpoch {
		sess.maxEpoch = connEpoch
		// Invalidate any older-epoch handles belonging to this client session.
		for id, h := range s.stageHandles {
			if h != nil && h.clientSessionID == clientSessionID && h.connEpoch < connEpoch {
				delete(s.stageHandles, id)
			}
		}
	}
	return sess.revoked, nil
}

func (s *Server) pruneStageHandlesLocked(now time.Time) {
	for id, h := range s.stageHandles {
		if h == nil || h.consumed || (!h.expiresAt.IsZero() && now.After(h.expiresAt)) {
			delete(s.stageHandles, id)
		}
	}
}

func (s *Server) isSessionEpochCurrent(clientSessionID string, connEpoch uint64) bool {
	if clientSessionID == "" {
		return true
	}
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	sess := s.sessions[clientSessionID]
	if sess == nil {
		return true
	}
	return !sess.revoked.Load() && connEpoch >= sess.maxEpoch
}

func writeRPC(w http.ResponseWriter, res any, err error) {
	w.Header().Set("Content-Type", "application/json")
	var resp rpcResponse
	if err != nil {
		resp.Error = err.Error()
	} else if res != nil {
		b, mErr := json.Marshal(res)
		if mErr != nil {
			resp.Error = mErr.Error()
		} else {
			resp.Result = b
		}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "list_workspace_roots":
		return s.svc.ListWorkspaceRoots(ctx)
	case "list_files":
		var p struct{ Pattern string }
		_ = json.Unmarshal(raw, &p)
		return s.svc.ListFiles(ctx, p.Pattern)
	case "active_context":
		return s.svc.ActiveContext(ctx)
	case "open_file":
		var p struct {
			Path string
			Line int
			Col  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.OpenFile(ctx, p.Path, p.Line, p.Col)
	case "read_file":
		var p struct {
			Path      string
			StartLine int
			EndLine   int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.ReadFile(ctx, p.Path, p.StartLine, p.EndLine)
	case "edit_file":
		var p engine.EditRequest
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.EditFile(ctx, p)
	case "save_file":
		var p struct{ Path string }
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return nil, s.svc.SaveFile(ctx, p.Path)
	case "diagnostics":
		var p struct{ Path string }
		_ = json.Unmarshal(raw, &p)
		return s.svc.Diagnostics(ctx, p.Path)
	case "hover":
		var p struct {
			Path string
			Line int
			Col  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.Hover(ctx, p.Path, p.Line, p.Col)
	case "definition":
		var p struct {
			Path string
			Line int
			Col  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.Definition(ctx, p.Path, p.Line, p.Col)
	case "references":
		var p struct {
			Path        string
			Line        int
			Col         int
			IncludeDecl bool
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.References(ctx, p.Path, p.Line, p.Col, p.IncludeDecl)
	case "implementations":
		var p struct {
			Path string
			Line int
			Col  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.Implementations(ctx, p.Path, p.Line, p.Col)
	case "document_symbols":
		var p struct{ Path string }
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.DocumentSymbols(ctx, p.Path)
	case "format_file":
		var p struct{ Path string }
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.FormatFile(ctx, p.Path)
	case "toggle_breakpoint":
		var p struct {
			Path      string
			Line      int
			Condition string
			Source    string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		added, err := s.svc.ToggleBreakpoint(ctx, p.Path, p.Line, p.Condition, p.Source)
		return map[string]bool{"added": added}, err
	case "list_breakpoints":
		return s.svc.ListBreakpoints(ctx)
	case "debug_launch":
		var p dap.LaunchConfig
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.DebugLaunch(ctx, p)
	case "debug_state":
		return s.svc.DebugState(ctx)
	case "debug_control":
		var p struct{ Action string }
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.DebugControl(ctx, p.Action)
	case "debug_eval":
		var p struct {
			Expr    string
			FrameID int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.DebugEval(ctx, p.Expr, p.FrameID)
	case "debug_select_frame":
		var p struct{ FrameID int }
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.DebugSelectFrame(ctx, p.FrameID)
	case "run_tests":
		var p gotools.TestRequest
		_ = json.Unmarshal(raw, &p)
		return s.svc.RunTests(ctx, p)
	case "run_profile":
		var p gotools.ProfileRequest
		_ = json.Unmarshal(raw, &p)
		return s.svc.RunProfile(ctx, p)
	case "workspace_search":
		var p engine.SearchRequest
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.WorkspaceSearch(ctx, p)
	case "git_status":
		var p struct{ Root string }
		_ = json.Unmarshal(raw, &p)
		return s.svc.GitStatus(ctx, p.Root)
	case "git_status_all":
		return s.svc.GitStatusAll(ctx)
	case "git_diff":
		var p struct {
			RelPath string
			Staged  bool
			Root    string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.GitDiff(ctx, p.RelPath, p.Staged, p.Root)
	case "create_workspace_file":
		var p struct {
			RelPath string
			Content string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.CreateWorkspaceFile(ctx, p.RelPath, p.Content)
	case "rename_workspace_path":
		var p struct {
			OldRel string
			NewRel string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.RenameWorkspacePath(ctx, p.OldRel, p.NewRel)
	case "delete_workspace_path":
		var p struct{ RelPath string }
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return nil, s.svc.DeleteWorkspacePath(ctx, p.RelPath)
	case "type_definition":
		var p struct {
			Path string
			Line int
			Col  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.TypeDefinition(ctx, p.Path, p.Line, p.Col)
	case "workspace_symbols":
		var p struct{ Query string }
		_ = json.Unmarshal(raw, &p)
		return s.svc.WorkspaceSymbols(ctx, p.Query)
	case "rename_symbol":
		var p struct {
			Path    string
			Line    int
			Col     int
			NewName string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.RenameSymbol(ctx, p.Path, p.Line, p.Col, p.NewName)
	case "code_actions":
		var p struct {
			Path    string
			Line    int
			Col     int
			EndLine int
			EndCol  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.CodeActions(ctx, p.Path, p.Line, p.Col, p.EndLine, p.EndCol)
	case "run_go_check":
		var p struct {
			Kind string
			Pkg  string
			Root string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.RunGoCheck(ctx, p.Kind, p.Pkg, p.Root)
	case "git_log":
		var p struct {
			Limit int
			Query string
			Root  string
		}
		_ = json.Unmarshal(raw, &p)
		return s.svc.GitLog(ctx, p.Limit, p.Query, p.Root)
	case "git_blame":
		var p struct {
			RelPath string
			Root    string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return s.svc.GitBlame(ctx, p.RelPath, p.Root)
	case "git_stage":
		if s.closing.Load() {
			return nil, errors.New("IPC server is shutting down")
		}
		paths, root, err := decodeStrictIPCGitStageParams(raw)
		if err != nil {
			return nil, err
		}
		meta := ipcClientMetaFromContext(ctx)
		s.stageMu.Lock()
		revokedFlag, sessErr := s.trackSessionEpochLocked(meta.clientSessionID, meta.connEpoch)
		s.stageMu.Unlock()
		if sessErr != nil {
			return nil, sessErr
		}
		execCtx := engine.WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
			if err := vctx.Err(); err != nil {
				return err
			}
			if s.closing.Load() {
				return errors.New("IPC server is shutting down")
			}
			if !s.isSessionEpochCurrent(meta.clientSessionID, meta.connEpoch) {
				return errors.New("git_stage invalidated: IPC session or connection epoch changed on server")
			}
			return nil
		})
		execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.closing.Load() {
				return errors.New("IPC server is shutting down")
			}
			if revokedFlag != nil && revokedFlag.Load() {
				return errors.New("git_stage invalidated: IPC client session revoked")
			}
			return nil
		})
		return nil, s.svc.GitStage(execCtx, paths, root)
	case "prepare_git_stage_handle":
		if s.closing.Load() {
			return nil, errors.New("IPC server is shutting down")
		}
		planner, ok := s.svc.(engine.GitStagePlanService)
		if !ok {
			return nil, errors.New("git_stage plan handles not supported by backend service")
		}
		paths, root, err := decodeStrictIPCGitStageParams(raw)
		if err != nil {
			return nil, err
		}
		meta := ipcClientMetaFromContext(ctx)
		s.stageMu.Lock()
		_, sessErr := s.trackSessionEpochLocked(meta.clientSessionID, meta.connEpoch)
		s.stageMu.Unlock()
		if sessErr != nil {
			return nil, sessErr
		}
		handle, err := planner.PrepareGitStageHandle(ctx, paths, root)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		s.stageMu.Lock()
		if s.closing.Load() {
			s.stageMu.Unlock()
			return nil, errors.New("IPC server is shutting down")
		}
		if _, err := s.trackSessionEpochLocked(meta.clientSessionID, meta.connEpoch); err != nil {
			s.stageMu.Unlock()
			return nil, err
		}
		if s.stageHandles == nil {
			s.stageHandles = make(map[string]*ipcServerStageHandle)
		}
		s.pruneStageHandlesLocked(now)
		s.stageHandles[handle.HandleID] = &ipcServerStageHandle{
			callerKey:       meta.stageCallerKey,
			reviewSource:    meta.reviewSource,
			clientSessionID: meta.clientSessionID,
			connEpoch:       meta.connEpoch,
			expiresAt:       handle.ExpiresAt,
		}
		s.stageMu.Unlock()
		return handle, nil
	case "verify_git_stage_handle":
		if s.closing.Load() {
			return nil, errors.New("IPC server is shutting down")
		}
		planner, ok := s.svc.(engine.GitStagePlanService)
		if !ok {
			return nil, errors.New("git_stage plan handles not supported by backend service")
		}
		var p struct {
			HandleID string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		meta := ipcClientMetaFromContext(ctx)
		now := time.Now()
		s.stageMu.Lock()
		if _, err := s.trackSessionEpochLocked(meta.clientSessionID, meta.connEpoch); err != nil {
			s.stageMu.Unlock()
			return nil, err
		}
		entry := s.stageHandles[p.HandleID]
		if entry == nil || entry.consumed {
			s.stageMu.Unlock()
			return nil, fmt.Errorf("git_stage plan handle %q is unknown or consumed on IPC server", p.HandleID)
		}
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(s.stageHandles, p.HandleID)
			s.stageMu.Unlock()
			return nil, fmt.Errorf("git_stage plan handle %q expired on IPC server", p.HandleID)
		}
		if entry.callerKey != meta.stageCallerKey ||
			entry.reviewSource != meta.reviewSource ||
			entry.clientSessionID != meta.clientSessionID ||
			entry.connEpoch != meta.connEpoch {
			s.stageMu.Unlock()
			return nil, fmt.Errorf("git_stage plan handle %q unauthorized for IPC caller/session", p.HandleID)
		}
		expiresAt := entry.expiresAt
		s.stageMu.Unlock()
		if err := planner.VerifyGitStageHandle(ctx, p.HandleID); err != nil {
			return nil, err
		}
		if !expiresAt.IsZero() && time.Now().After(expiresAt) {
			return nil, fmt.Errorf("git_stage plan handle %q expired during verification", p.HandleID)
		}
		return nil, nil
	case "execute_git_stage_handle":
		if s.closing.Load() {
			return nil, errors.New("IPC server is shutting down")
		}
		planner, ok := s.svc.(engine.GitStagePlanService)
		if !ok {
			return nil, errors.New("git_stage plan handles not supported by backend service")
		}
		var p struct {
			HandleID string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		meta := ipcClientMetaFromContext(ctx)
		now := time.Now()
		s.stageMu.Lock()
		revokedFlag, sessErr := s.trackSessionEpochLocked(meta.clientSessionID, meta.connEpoch)
		if sessErr != nil {
			s.stageMu.Unlock()
			return nil, sessErr
		}
		s.pruneStageHandlesLocked(now)
		entry := s.stageHandles[p.HandleID]
		if entry == nil || entry.consumed {
			s.stageMu.Unlock()
			return nil, fmt.Errorf("git_stage plan handle %q is invalid, expired, or already consumed on IPC server", p.HandleID)
		}
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(s.stageHandles, p.HandleID)
			s.stageMu.Unlock()
			return nil, fmt.Errorf("git_stage plan handle %q expired on IPC server", p.HandleID)
		}
		if entry.callerKey != meta.stageCallerKey ||
			entry.reviewSource != meta.reviewSource ||
			entry.clientSessionID != meta.clientSessionID ||
			entry.connEpoch != meta.connEpoch {
			// Reject unauthorized caller/session WITHOUT consuming the valid handle.
			s.stageMu.Unlock()
			return nil, fmt.Errorf("git_stage plan handle %q unauthorized for IPC caller/session", p.HandleID)
		}
		entry.consumed = true
		expiresAt := entry.expiresAt
		delete(s.stageHandles, p.HandleID)
		s.stageMu.Unlock()

		execCtx := engine.WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
			if err := vctx.Err(); err != nil {
				return err
			}
			if s.closing.Load() {
				return errors.New("IPC server is shutting down")
			}
			if !expiresAt.IsZero() && time.Now().After(expiresAt) {
				return fmt.Errorf("git_stage plan handle %q expired during server execution", p.HandleID)
			}
			if !s.isSessionEpochCurrent(meta.clientSessionID, meta.connEpoch) {
				return fmt.Errorf("git_stage plan handle %q invalidated: IPC session or epoch changed", p.HandleID)
			}
			return nil
		})
		execCtx = engine.WithGitStageFinalizeCheck(execCtx, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.closing.Load() {
				return errors.New("IPC server is shutting down")
			}
			if !expiresAt.IsZero() && time.Now().After(expiresAt) {
				return fmt.Errorf("git_stage plan handle %q expired before launch", p.HandleID)
			}
			if revokedFlag != nil && revokedFlag.Load() {
				return fmt.Errorf("git_stage plan handle %q invalidated: IPC session revoked", p.HandleID)
			}
			return nil
		})
		return nil, planner.ExecuteGitStageHandle(execCtx, p.HandleID)
	case "git_commit":
		var p struct {
			Message string
			Root    string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return nil, s.svc.GitCommit(ctx, p.Message, p.Root)
	case "request_mcp_permission":
		var p struct {
			Tool     string
			Risk     string
			ArgsJSON string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return nil, s.svc.RequestMCPPermission(ctx, p.Tool, p.Risk, p.ArgsJSON)
	case "record_mcp_call":
		var p engine.MCPCallRecord
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return nil, s.svc.RecordMCPCall(ctx, p)
	case "call_hierarchy":
		hp, ok := s.svc.(engine.HierarchyProvider)
		if !ok {
			return nil, errors.New("call hierarchy not supported by backend service")
		}
		var p struct {
			Path      string
			Line      int
			Col       int
			Direction string
			MaxDepth  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return hp.CallHierarchy(ctx, p.Path, p.Line, p.Col, p.Direction, p.MaxDepth)
	case "type_hierarchy":
		hp, ok := s.svc.(engine.HierarchyProvider)
		if !ok {
			return nil, errors.New("type hierarchy not supported by backend service")
		}
		var p struct {
			Path      string
			Line      int
			Col       int
			Direction string
			MaxDepth  int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return hp.TypeHierarchy(ctx, p.Path, p.Line, p.Col, p.Direction, p.MaxDepth)
	case "debug_set_variable":
		ctrl, ok := s.svc.(engine.DebugAdvancedController)
		if !ok {
			return nil, errors.New("debug variable mutation not supported by backend service")
		}
		var p struct {
			ParentRef int
			Name      string
			Value     string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return ctrl.DebugSetVariable(ctx, p.ParentRef, p.Name, p.Value)
	case "debug_watches":
		ctrl, ok := s.svc.(engine.DebugAdvancedController)
		if !ok {
			return nil, errors.New("debug watches not supported by backend service")
		}
		return ctrl.DebugWatches(ctx)
	case "debug_set_watches":
		ctrl, ok := s.svc.(engine.DebugAdvancedController)
		if !ok {
			return nil, errors.New("debug watches not supported by backend service")
		}
		var p struct {
			Exprs []string
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return ctrl.DebugSetWatches(ctx, p.Exprs)
	case "debug_set_breakpoints_muted":
		ctrl, ok := s.svc.(engine.DebugAdvancedController)
		if !ok {
			return nil, errors.New("debug breakpoint muting not supported by backend service")
		}
		var p struct {
			Muted bool
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return ctrl.DebugSetBreakpointsMuted(ctx, p.Muted)
	case "debug_set_exception_filters":
		ctrl, ok := s.svc.(engine.DebugAdvancedController)
		if !ok {
			return nil, errors.New("debug exception filters not supported by backend service")
		}
		var p struct {
			Filters []string
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return ctrl.DebugSetExceptionFilters(ctx, p.Filters)
	case "debug_select_thread":
		ctrl, ok := s.svc.(engine.DebugM2Controller)
		if !ok {
			return nil, errors.New("debug thread selection not supported by backend service")
		}
		var p struct {
			ThreadID int
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return ctrl.DebugSelectThread(ctx, p.ThreadID)
	case "debug_dump_goroutines":
		ctrl, ok := s.svc.(engine.DebugM2Controller)
		if !ok {
			return nil, errors.New("debug goroutine dump not supported by backend service")
		}
		return ctrl.DebugDumpGoroutines(ctx)
	case "discover_debug_processes":
		ctrl, ok := s.svc.(engine.DebugM2Controller)
		if !ok {
			return nil, errors.New("debug process discovery not supported by backend service")
		}
		return ctrl.DiscoverDebugProcesses(ctx)
	case "deps_list":
		ctrl, ok := s.svc.(engine.DepsController)
		if !ok {
			return nil, errors.New("dependency inspection not supported by backend service")
		}
		var p struct {
			Root           string
			IncludeUpdates bool
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return ctrl.DepsList(ctx, p.Root, p.IncludeUpdates)
	case "deps_sync":
		ctrl, ok := s.svc.(engine.DepsController)
		if !ok {
			return nil, errors.New("dependency sync not supported by backend service")
		}
		var p struct {
			Root       string
			ProviderID string
			ActionID   string
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return ctrl.DepsSync(ctx, p.Root, p.ProviderID, p.ActionID)
	case "deps_vulncheck":
		ctrl, ok := s.svc.(engine.DepsController)
		if !ok {
			return nil, errors.New("dependency vulnerability checking not supported by backend service")
		}
		var p struct {
			Root       string
			ProviderID string
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return ctrl.DepsVulnCheck(ctx, p.Root, p.ProviderID)
	case "update_breakpoint_spec":
		updater, ok := s.svc.(breakpointSpecUpdater)
		if !ok {
			return nil, errors.New("breakpoint spec updates not supported by backend service")
		}
		var p struct {
			Path         string
			Line         int
			Enabled      *bool
			Condition    string
			HitCondition string
			LogMessage   string
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		return nil, updater.UpdateBreakpointSpec(p.Path, p.Line, p.Enabled, p.Condition, p.HitCondition, p.LogMessage)
	default:
		return nil, fmt.Errorf("unknown ipc method %q", method)
	}
}

func decodeStrictIPCGitStageParams(raw json.RawMessage) ([]string, string, error) {
	var p struct {
		Paths json.RawMessage
		Root  json.RawMessage
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, "", err
	}
	trimmedPaths := bytes.TrimSpace(p.Paths)
	if len(trimmedPaths) == 0 || string(trimmedPaths) == "null" {
		return nil, "", errors.New("git_stage paths must be a non-empty array of strings")
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmedPaths, &rawItems); err != nil {
		return nil, "", fmt.Errorf("git_stage paths must be an array of strings: %w", err)
	}
	if len(rawItems) == 0 {
		return nil, "", errors.New("git_stage paths must not be empty")
	}
	paths := make([]string, 0, len(rawItems))
	for i, item := range rawItems {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || trimmed[0] != '"' {
			return nil, "", fmt.Errorf("git_stage paths[%d] must be a non-empty string", i)
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, "", fmt.Errorf("git_stage paths[%d] invalid string: %w", i, err)
		}
		if s == "" || bytes.IndexByte([]byte(s), 0) >= 0 {
			return nil, "", fmt.Errorf("git_stage paths[%d] must be a non-empty NUL-free string", i)
		}
		paths = append(paths, s)
	}
	var root string
	trimmedRoot := bytes.TrimSpace(p.Root)
	if len(trimmedRoot) > 0 && string(trimmedRoot) != "null" {
		if trimmedRoot[0] != '"' {
			return nil, "", errors.New("git_stage root must be a string")
		}
		if err := json.Unmarshal(trimmedRoot, &root); err != nil {
			return nil, "", fmt.Errorf("git_stage root invalid string: %w", err)
		}
		if bytes.IndexByte([]byte(root), 0) >= 0 {
			return nil, "", errors.New("git_stage root contains invalid NUL byte")
		}
	}
	return paths, root, nil
}

type breakpointSpecUpdater interface {
	UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error
}

// Client implements engine.Service, engine.HierarchyProvider,
// engine.DebugAdvancedController, engine.DebugM2Controller, and
// engine.DepsController by forwarding calls over a Unix socket to a live GUI
// instance.
type Client struct {
	sockPath    string
	sessionID   string
	httpCli     *http.Client
	closed      atomic.Bool
	closeCtx    context.Context
	closeCancel context.CancelFunc
}

func newIPCClientSessionID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "ipcs-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("ipcs-%d", time.Now().UnixNano())
}

var (
	_ engine.Service                 = (*Client)(nil)
	_ engine.HierarchyProvider       = (*Client)(nil)
	_ engine.DebugAdvancedController = (*Client)(nil)
	_ engine.DebugM2Controller       = (*Client)(nil)
	_ engine.DepsController          = (*Client)(nil)
	_ engine.GitStagePlanService     = (*Client)(nil)
)

// Dial attempts to connect to a running GUI instance for rootDir.
func Dial(rootDir string) (*Client, error) {
	return dial(context.Background(), rootDir, 150*time.Second)
}

// DialAttached keeps the initial health check bounded. Individual calls use
// their MCP request context, including while a human is reviewing an approval.
func DialAttached(ctx context.Context, rootDir string) (*Client, error) {
	return dial(ctx, rootDir, 0)
}

func dial(ctx context.Context, rootDir string, timeout time.Duration) (*Client, error) {
	sock := SocketPath(rootDir)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	cli := &Client{
		sockPath:    sock,
		sessionID:   newIPCClientSessionID(),
		httpCli:     &http.Client{Transport: tr, Timeout: timeout},
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/health", nil)
	resp, err := cli.httpCli.Do(req)
	if err != nil {
		closeCancel()
		return nil, err
	}
	// Consume the tiny health response before the first RPC so the
	// transport can immediately reuse this connection.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		closeCancel()
		return nil, fmt.Errorf("unexpected health status: %d", resp.StatusCode)
	}
	return cli, nil
}

func (c *Client) Close() error {
	c.closed.Store(true)
	if c.closeCancel != nil {
		c.closeCancel()
	}
	if c.httpCli != nil {
		c.httpCli.CloseIdleConnections()
	}
	return nil
}

func (c *Client) bindClientContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithCancel(ctx)
	if c.closed.Load() {
		cancel()
		return callCtx, cancel
	}
	if c.closeCtx == nil {
		return callCtx, cancel
	}
	stop := context.AfterFunc(c.closeCtx, cancel)
	return callCtx, func() {
		stop()
		cancel()
	}
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	if c.closed.Load() {
		return net.ErrClosed
	}
	callCtx, cancelCall := c.bindClientContext(ctx)
	defer cancelCall()

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	body, err := json.Marshal(rpcRequest{
		Method:          method,
		Params:          rawParams,
		ReviewSource:    engine.ReviewSource(callCtx),
		StageCallerKey:  engine.GitStageCallerKey(callCtx),
		ClientSessionID: c.sessionID,
		ConnEpoch:       ipcConnEpochFromContext(callCtx),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, "http://unix/rpc", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var rpcResp rpcResponse
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return err
	}
	if rpcResp.Error != "" {
		return errors.New(rpcResp.Error)
	}
	if out != nil && len(rpcResp.Result) > 0 {
		return json.Unmarshal(rpcResp.Result, out)
	}
	return nil
}

// callStageWithLocalGuard enforces local Go context guards BEFORE sending a
// staging RPC over IPC and cancels the in-flight HTTP request immediately if
// any local guard or client lifecycle trips while waiting on the remote server.
// Mid-flight transport failures are annotated as uncertain rather than unwritten.
func (c *Client) callStageWithLocalGuard(ctx context.Context, method string, params any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := engine.VerifyGitStagePreExec(ctx); err != nil {
		return err
	}
	if c.closed.Load() {
		return errors.New("git_stage aborted: IPC client closed before send")
	}

	callCtx, cancelCall := c.bindClientContext(ctx)
	defer cancelCall()

	var (
		guardMu  sync.Mutex
		guardErr error
	)
	stopMon := make(chan struct{})
	monDone := make(chan struct{})
	if engine.HasGitStagePreExecGuard(ctx) {
		go func() {
			defer close(monDone)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopMon:
					return
				case <-callCtx.Done():
					return
				case <-ticker.C:
					if err := engine.VerifyGitStagePreExec(callCtx); err != nil {
						guardMu.Lock()
						if guardErr == nil {
							guardErr = err
						}
						guardMu.Unlock()
						cancelCall()
						return
					}
				}
			}
		}()
	} else {
		close(monDone)
	}

	err := c.call(callCtx, method, params, out)
	close(stopMon)
	<-monDone

	if err == nil {
		return nil
	}
	guardMu.Lock()
	gErr := guardErr
	guardMu.Unlock()
	if gErr != nil {
		return gErr
	}
	if isTransportError(err) {
		return fmt.Errorf("git_stage IPC connection lost while request was in flight (outcome uncertain): %w", err)
	}
	return err
}

func (c *Client) ListWorkspaceRoots(ctx context.Context) ([]engine.WorkspaceRoot, error) {
	var out []engine.WorkspaceRoot
	err := c.call(ctx, "list_workspace_roots", nil, &out)
	return out, err
}

func (c *Client) ListFiles(ctx context.Context, pattern string) ([]engine.FileEntry, error) {
	var out []engine.FileEntry
	err := c.call(ctx, "list_files", map[string]any{"Pattern": pattern}, &out)
	return out, err
}

func (c *Client) ActiveContext(ctx context.Context) (*engine.ActiveContext, error) {
	var out engine.ActiveContext
	err := c.call(ctx, "active_context", nil, &out)
	return &out, err
}

func (c *Client) OpenFile(ctx context.Context, path string, line, col int) (*engine.ReadResult, error) {
	var out engine.ReadResult
	err := c.call(ctx, "open_file", map[string]any{"Path": path, "Line": line, "Col": col}, &out)
	return &out, err
}

func (c *Client) ReadFile(ctx context.Context, path string, startLine, endLine int) (*engine.ReadResult, error) {
	var out engine.ReadResult
	err := c.call(ctx, "read_file", map[string]any{"Path": path, "StartLine": startLine, "EndLine": endLine}, &out)
	return &out, err
}

func (c *Client) EditFile(ctx context.Context, req engine.EditRequest) (*engine.EditResult, error) {
	var out engine.EditResult
	err := c.call(ctx, "edit_file", req, &out)
	return &out, err
}

func (c *Client) SaveFile(ctx context.Context, path string) error {
	return c.call(ctx, "save_file", map[string]any{"Path": path}, nil)
}

func (c *Client) Diagnostics(ctx context.Context, path string) ([]engine.DiagnosticInfo, error) {
	var out []engine.DiagnosticInfo
	err := c.call(ctx, "diagnostics", map[string]any{"Path": path}, &out)
	return out, err
}

func (c *Client) Hover(ctx context.Context, path string, line, col int) (*engine.HoverInfo, error) {
	var out engine.HoverInfo
	err := c.call(ctx, "hover", map[string]any{"Path": path, "Line": line, "Col": col}, &out)
	return &out, err
}

func (c *Client) Definition(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	var out []engine.LocationInfo
	err := c.call(ctx, "definition", map[string]any{"Path": path, "Line": line, "Col": col}, &out)
	return out, err
}

func (c *Client) References(ctx context.Context, path string, line, col int, includeDecl bool) ([]engine.LocationInfo, error) {
	var out []engine.LocationInfo
	err := c.call(ctx, "references", map[string]any{"Path": path, "Line": line, "Col": col, "IncludeDecl": includeDecl}, &out)
	return out, err
}

func (c *Client) Implementations(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	var out []engine.LocationInfo
	err := c.call(ctx, "implementations", map[string]any{"Path": path, "Line": line, "Col": col}, &out)
	return out, err
}

func (c *Client) DocumentSymbols(ctx context.Context, path string) ([]engine.SymbolInfo, error) {
	var out []engine.SymbolInfo
	err := c.call(ctx, "document_symbols", map[string]any{"Path": path}, &out)
	return out, err
}

func (c *Client) FormatFile(ctx context.Context, path string) (*engine.EditResult, error) {
	var out engine.EditResult
	err := c.call(ctx, "format_file", map[string]any{"Path": path}, &out)
	return &out, err
}

func (c *Client) ToggleBreakpoint(ctx context.Context, path string, line int, condition, source string) (bool, error) {
	var out struct {
		Added bool `json:"added"`
	}
	err := c.call(ctx, "toggle_breakpoint", map[string]any{
		"Path": path, "Line": line, "Condition": condition, "Source": source,
	}, &out)
	return out.Added, err
}

func (c *Client) ListBreakpoints(ctx context.Context) ([]engine.Breakpoint, error) {
	var out []engine.Breakpoint
	err := c.call(ctx, "list_breakpoints", nil, &out)
	return out, err
}

func (c *Client) DebugLaunch(ctx context.Context, cfg dap.LaunchConfig) (*dap.Snapshot, error) {
	var out dap.Snapshot
	err := c.call(ctx, "debug_launch", cfg, &out)
	return &out, err
}

func (c *Client) DebugState(ctx context.Context) (*dap.Snapshot, error) {
	var out dap.Snapshot
	err := c.call(ctx, "debug_state", nil, &out)
	return &out, err
}

func (c *Client) DebugControl(ctx context.Context, action string) (*dap.Snapshot, error) {
	var out dap.Snapshot
	err := c.call(ctx, "debug_control", map[string]any{"Action": action}, &out)
	return &out, err
}

func (c *Client) DebugEval(ctx context.Context, expr string, frameID int) (*engine.EvalResult, error) {
	var out engine.EvalResult
	err := c.call(ctx, "debug_eval", map[string]any{"Expr": expr, "FrameID": frameID}, &out)
	return &out, err
}

func (c *Client) DebugSelectFrame(ctx context.Context, frameID int) (*dap.Snapshot, error) {
	var out dap.Snapshot
	err := c.call(ctx, "debug_select_frame", map[string]any{"FrameID": frameID}, &out)
	return &out, err
}

func (c *Client) RunTests(ctx context.Context, req gotools.TestRequest) (*gotools.TestReport, error) {
	var out gotools.TestReport
	err := c.call(ctx, "run_tests", req, &out)
	return &out, err
}

func (c *Client) RunProfile(ctx context.Context, req gotools.ProfileRequest) (*gotools.ProfileReport, error) {
	var out gotools.ProfileReport
	err := c.call(ctx, "run_profile", req, &out)
	return &out, err
}

func (c *Client) WorkspaceSearch(ctx context.Context, req engine.SearchRequest) ([]engine.SearchMatch, error) {
	var out []engine.SearchMatch
	err := c.call(ctx, "workspace_search", req, &out)
	return out, err
}

func (c *Client) GitStatus(ctx context.Context, root string) (*git.StatusSnapshot, error) {
	var out git.StatusSnapshot
	err := c.call(ctx, "git_status", map[string]any{"Root": root}, &out)
	return &out, err
}

func (c *Client) GitStatusAll(ctx context.Context) ([]engine.GitRootStatus, error) {
	var out []engine.GitRootStatus
	err := c.call(ctx, "git_status_all", nil, &out)
	return out, err
}

func (c *Client) GitDiff(ctx context.Context, relPath string, staged bool, root string) (*git.FileDiffResult, error) {
	var out git.FileDiffResult
	err := c.call(ctx, "git_diff", map[string]any{"RelPath": relPath, "Staged": staged, "Root": root}, &out)
	return &out, err
}

func (c *Client) RequestMCPPermission(ctx context.Context, tool, risk, argsJSON string) error {
	return c.call(ctx, "request_mcp_permission", map[string]any{
		"Tool": tool, "Risk": risk, "ArgsJSON": argsJSON,
	}, nil)
}

func (c *Client) RecordMCPCall(ctx context.Context, rec engine.MCPCallRecord) error {
	return c.call(ctx, "record_mcp_call", rec, nil)
}

func (c *Client) CreateWorkspaceFile(ctx context.Context, relPath, content string) (string, error) {
	var out string
	err := c.call(ctx, "create_workspace_file", map[string]any{"RelPath": relPath, "Content": content}, &out)
	return out, err
}

func (c *Client) RenameWorkspacePath(ctx context.Context, oldRel, newRel string) (string, error) {
	var out string
	err := c.call(ctx, "rename_workspace_path", map[string]any{"OldRel": oldRel, "NewRel": newRel}, &out)
	return out, err
}

func (c *Client) DeleteWorkspacePath(ctx context.Context, relPath string) error {
	return c.call(ctx, "delete_workspace_path", map[string]any{"RelPath": relPath}, nil)
}

func (c *Client) TypeDefinition(ctx context.Context, path string, line, col int) ([]engine.LocationInfo, error) {
	var out []engine.LocationInfo
	err := c.call(ctx, "type_definition", map[string]any{"Path": path, "Line": line, "Col": col}, &out)
	return out, err
}

func (c *Client) WorkspaceSymbols(ctx context.Context, query string) ([]engine.SymbolEntry, error) {
	var out []engine.SymbolEntry
	err := c.call(ctx, "workspace_symbols", map[string]any{"Query": query}, &out)
	return out, err
}

func (c *Client) RenameSymbol(ctx context.Context, path string, line, col int, newName string) ([]string, error) {
	var out []string
	err := c.call(ctx, "rename_symbol", map[string]any{"Path": path, "Line": line, "Col": col, "NewName": newName}, &out)
	return out, err
}

func (c *Client) CodeActions(ctx context.Context, path string, line, col, endLine, endCol int) ([]engine.CodeActionInfo, error) {
	var out []engine.CodeActionInfo
	err := c.call(ctx, "code_actions", map[string]any{"Path": path, "Line": line, "Col": col, "EndLine": endLine, "EndCol": endCol}, &out)
	return out, err
}

func (c *Client) RunGoCheck(ctx context.Context, kind, pkg, root string) (*engine.GoCheckResult, error) {
	var out engine.GoCheckResult
	err := c.call(ctx, "run_go_check", map[string]any{"Kind": kind, "Pkg": pkg, "Root": root}, &out)
	return &out, err
}

func (c *Client) GitLog(ctx context.Context, limit int, query, root string) ([]git.Commit, error) {
	var out []git.Commit
	err := c.call(ctx, "git_log", map[string]any{"Limit": limit, "Query": query, "Root": root}, &out)
	return out, err
}

func (c *Client) GitBlame(ctx context.Context, relPath, root string) ([]git.BlameLine, error) {
	var out []git.BlameLine
	err := c.call(ctx, "git_blame", map[string]any{"RelPath": relPath, "Root": root}, &out)
	return out, err
}

func (c *Client) GitStage(ctx context.Context, paths []string, root string) error {
	if err := engine.ValidateGitStagePaths(paths); err != nil {
		return err
	}
	return c.callStageWithLocalGuard(ctx, "git_stage", map[string]any{"Paths": paths, "Root": root}, nil)
}

func (c *Client) PrepareGitStageHandle(ctx context.Context, paths []string, root string) (*engine.GitStagePlanHandle, error) {
	if err := engine.ValidateGitStagePaths(paths); err != nil {
		return nil, err
	}
	var out engine.GitStagePlanHandle
	if err := c.call(ctx, "prepare_git_stage_handle", map[string]any{"Paths": paths, "Root": root}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) VerifyGitStageHandle(ctx context.Context, handleID string) error {
	return c.call(ctx, "verify_git_stage_handle", map[string]any{"HandleID": handleID}, nil)
}

func (c *Client) ExecuteGitStageHandle(ctx context.Context, handleID string) error {
	return c.callStageWithLocalGuard(ctx, "execute_git_stage_handle", map[string]any{"HandleID": handleID}, nil)
}

func (c *Client) GitCommit(ctx context.Context, message, root string) error {
	return c.call(ctx, "git_commit", map[string]any{"Message": message, "Root": root}, nil)
}

func (c *Client) CallHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	var out []engine.HierarchyNode
	err := c.call(ctx, "call_hierarchy", map[string]any{
		"Path": path, "Line": line, "Col": col, "Direction": direction, "MaxDepth": maxDepth,
	}, &out)
	return out, err
}

func (c *Client) TypeHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]engine.HierarchyNode, error) {
	var out []engine.HierarchyNode
	err := c.call(ctx, "type_hierarchy", map[string]any{
		"Path": path, "Line": line, "Col": col, "Direction": direction, "MaxDepth": maxDepth,
	}, &out)
	return out, err
}

func (c *Client) DebugSetVariable(ctx context.Context, parentRef int, name, value string) (dap.Variable, error) {
	var out dap.Variable
	err := c.call(ctx, "debug_set_variable", map[string]any{
		"ParentRef": parentRef, "Name": name, "Value": value,
	}, &out)
	return out, err
}

func (c *Client) DebugWatches(ctx context.Context) ([]string, error) {
	var out []string
	err := c.call(ctx, "debug_watches", nil, &out)
	return out, err
}

func (c *Client) DebugSetWatches(ctx context.Context, exprs []string) (*dap.Snapshot, error) {
	var out *dap.Snapshot
	if err := c.call(ctx, "debug_set_watches", map[string]any{"Exprs": exprs}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) DebugSetBreakpointsMuted(ctx context.Context, muted bool) (*dap.Snapshot, error) {
	var out *dap.Snapshot
	if err := c.call(ctx, "debug_set_breakpoints_muted", map[string]any{"Muted": muted}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) DebugSetExceptionFilters(ctx context.Context, filters []string) (*dap.Snapshot, error) {
	var out *dap.Snapshot
	if err := c.call(ctx, "debug_set_exception_filters", map[string]any{"Filters": filters}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) DebugSelectThread(ctx context.Context, threadID int) (*dap.Snapshot, error) {
	var out *dap.Snapshot
	if err := c.call(ctx, "debug_select_thread", map[string]any{"ThreadID": threadID}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) DebugDumpGoroutines(ctx context.Context) (string, error) {
	var out string
	err := c.call(ctx, "debug_dump_goroutines", nil, &out)
	return out, err
}

func (c *Client) DiscoverDebugProcesses(ctx context.Context) ([]dap.ProcessInfo, error) {
	var out []dap.ProcessInfo
	err := c.call(ctx, "discover_debug_processes", nil, &out)
	return out, err
}

func (c *Client) DepsList(ctx context.Context, root string, includeUpdates bool) ([]*deps.DependencyGraph, error) {
	var out []*deps.DependencyGraph
	err := c.call(ctx, "deps_list", map[string]any{
		"Root":           root,
		"IncludeUpdates": includeUpdates,
	}, &out)
	return out, err
}

func (c *Client) DepsSync(ctx context.Context, root, providerID, actionID string) (string, error) {
	var out string
	err := c.call(ctx, "deps_sync", map[string]any{
		"Root":       root,
		"ProviderID": providerID,
		"ActionID":   actionID,
	}, &out)
	return out, err
}

func (c *Client) DepsVulnCheck(ctx context.Context, root, providerID string) ([]deps.VulnAlert, error) {
	var out []deps.VulnAlert
	err := c.call(ctx, "deps_vulncheck", map[string]any{
		"Root":       root,
		"ProviderID": providerID,
	}, &out)
	return out, err
}

func (c *Client) UpdateBreakpointSpec(path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	return c.call(context.Background(), "update_breakpoint_spec", map[string]any{
		"Path":         path,
		"Line":         line,
		"Enabled":      enabled,
		"Condition":    condition,
		"HitCondition": hitCondition,
		"LogMessage":   logMessage,
	}, nil)
}
