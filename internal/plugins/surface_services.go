package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	gp "gode/pkg/godeplugin"
)

type effectBatch struct {
	view, op string
	revision uint64
	at       time.Time
	jobs     []gp.Effect
}

// The application owns the picker. A plugin supplies a suffix filter only.
// The return value stays in the host and is never put into an RPC frame.
type FilePicker func(context.Context, []string) (string, error)

// ActionExecutor dispatches a plugin-owned action requested by a native
// surface button through the host's standard permission-checked action flow.
type ActionExecutor func(context.Context, gp.ActionExecuteParams) error

// EffectHandlers provides host-owned callbacks for surface effects.
type EffectHandlers struct {
	Pick   FilePicker
	Action ActionExecutor
}

type PickedFile struct {
	owner    *EditorSession
	ref      ExtensionRef
	id, path string
	info     os.FileInfo
	expires  time.Time
	used     atomic.Bool
}

func (s *EditorSession) rememberEffects(req gp.EventRequest, res gp.EventResult) {
	s.batch = nil
	if len(res.RequestedEffects()) == 0 {
		return
	}
	jobs := slices.Clone(res.RequestedEffects())
	for i := range jobs {
		jobs[i].Extensions = slices.Clone(jobs[i].Extensions)
	}
	s.batch = &effectBatch{view: req.ViewID, op: req.OpID, revision: res.Revision, at: time.Now(), jobs: jobs}
}

func (s *EditorSession) allowed(capability, permission string) bool {
	return s.Alive() && slices.Contains(s.caps, capability) && hasPermission(s.owner.permissions, permission) && s.workspaceCurrent()
}

// RunEffects is entered after Event released the write gate. Taking the
// one-shot ticket before any I/O prevents a duplicate reply from repeating
// a dialog or storage write. No gate is held during a user prompt.
func (s *EditorSession) RunEffects(ctx context.Context, op string, pick FilePicker) (*PickedFile, error) {
	return s.RunEffectsWithHandlers(ctx, op, EffectHandlers{Pick: pick})
}

// RunEffectsWithHandlers executes all queued host effects for op using the
// provided host callbacks.
func (s *EditorSession) RunEffectsWithHandlers(ctx context.Context, op string, handlers EffectHandlers) (*PickedFile, error) {
	pick := handlers.Pick
	s.mu.Lock()
	ticket := s.batch
	if ticket == nil || ticket.op != op || !s.ticketLive(ticket) || time.Since(ticket.at) > 10*time.Second {
		s.mu.Unlock()
		return nil, errors.New("expired or consumed surface request")
	}
	s.batch = nil
	s.mu.Unlock()
	var selected *PickedFile
	for _, e := range ticket.jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !s.Alive() || !s.workspaceCurrent() {
			return nil, errInstanceRetired
		}
		reply := gp.EffectResult{SessionID: s.id, ViewID: ticket.view, OpID: ticket.op, EffectID: e.ID}
		var value any
		var err error
		switch e.Type {
		case "workspace.list":
			value, err = s.listWorkspace(ctx, e)
		case "workspace.pick":
			if !s.allowed(gp.CapabilityWorkspacePick, gp.PermissionDocumentRead) || pick == nil {
				err = os.ErrPermission
				break
			}
			var path string
			path, err = pick(ctx, slices.Clone(e.Extensions))
			if err != nil {
				break
			}
			if path == "" {
				err = context.Canceled
				break
			}
			selected, err = s.authorizePick(e, path)
			if err == nil {
				value = gp.WorkspaceEntry{ID: selected.id, Name: filepath.Base(selected.path), Kind: "file", Size: selected.info.Size()}
			}
		case "storage.get", "storage.set", "storage.delete":
			value, err = s.storage(e)
		case "plugin.action":
			if !s.Alive() || !slices.Contains(s.caps, gp.CapabilityAction) || !s.workspaceCurrent() || handlers.Action == nil {
				err = os.ErrPermission
				break
			}
			err = handlers.Action(ctx, gp.ActionExecuteParams{
				ActionID:    e.ActionID,
				DocumentURI: e.DocumentURI,
				Payload:     e.Payload,
			})
			if err == nil {
				value = gp.OKResult{OK: true}
			}
		default:
			err = os.ErrPermission
		}
		// Never include local paths or OS error strings in effect responses.
		switch {
		case errors.Is(err, os.ErrPermission):
			reply.Status = "denied"
		case errors.Is(err, context.Canceled):
			reply.Status = "cancelled"
		case err != nil:
			reply.Status = "failed"
		default:
			reply.Status = "ok"
			reply.Result, err = json.Marshal(value)
			if err != nil || !reply.Valid() {
				reply.Status, reply.Result = "failed", nil
			}
		}
		if err = s.deliverEffect(ctx, ticket, reply); err != nil {
			return nil, err
		}
	}
	return selected, nil
}

func (s *EditorSession) ticketLive(b *effectBatch) bool {
	_, ok := s.views[b.view]
	return ok && s.state.Revision == b.revision && !s.closed && s.Alive() && s.workspaceCurrent()
}

func (s *EditorSession) deliverEffect(ctx context.Context, b *effectBatch, res gp.EffectResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ticketLive(b) {
		return errInstanceRetired
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ack gp.OKResult
	if err := s.call(ctx, gp.MethodSurfaceEffectResult, res, &ack); err != nil {
		return err
	}
	if !ack.OK {
		return errors.New("missing effect acknowledgement")
	}
	return nil
}

// Only the host may redeem a selected path. A fresh, independent read-only
// editor is opened through the ordinary file lease and snapshot machinery.
func (s *EditorSession) authorizePick(e gp.Effect, name string) (*PickedFile, error) {
	if e.Mode != "read" || !s.allowed(gp.CapabilityWorkspacePick, gp.PermissionDocumentRead) || !filepath.IsAbs(name) {
		return nil, os.ErrPermission
	}
	name = filepath.Clean(name)
	if !slices.ContainsFunc(e.Extensions, func(suffix string) bool { return strings.HasSuffix(strings.ToLower(filepath.Base(name)), suffix) }) {
		return nil, os.ErrPermission
	}
	info, err := s.pickedIdentity(name)
	if err != nil || info.Size() > gp.MaxDocumentBytes {
		return nil, os.ErrPermission
	}
	for _, candidate := range s.manager.Registry().MatchEditors(name) {
		if candidate.PluginID != s.ref.PluginID || candidate.Generation != s.ref.Generation {
			continue
		}
		mode, _, err := s.manager.EditorAccess(candidate.ExtensionRef, name, true)
		if err == nil && mode == "read" {
			return &PickedFile{owner: s, id: randomHex(16), path: name, info: info, ref: candidate.ExtensionRef, expires: time.Now().Add(30 * time.Second)}, nil
		}
	}
	return nil, os.ErrPermission
}

func (p *PickedFile) Consume(m *Manager) (string, ExtensionRef, bool) {
	if p == nil || m != p.owner.manager || !p.used.CompareAndSwap(false, true) || time.Now().After(p.expires) || !p.owner.allowed(gp.CapabilityWorkspacePick, gp.PermissionDocumentRead) {
		return "", ExtensionRef{}, false
	}
	info, err := p.owner.pickedIdentity(p.path)
	if err != nil || !os.SameFile(p.info, info) || info.Size() != p.info.Size() || !info.ModTime().Equal(p.info.ModTime()) {
		return "", ExtensionRef{}, false
	}
	mode, _, err := m.EditorAccess(p.ref, p.path, true)
	if err != nil || mode != "read" {
		return "", ExtensionRef{}, false
	}
	return p.path, p.ref, true
}
