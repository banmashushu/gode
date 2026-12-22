package plugins

import (
	"context"
	"errors"
	"slices"
	"time"

	gp "gode/pkg/godeplugin"
)

type SurfaceCommand struct {
	Ref      ExtensionRef
	Location string
	Command  string
	Session  *EditorSession
	ViewID   string
	// Filename is used only for local selector validation. It is never sent.
	Filename string
}

type SurfaceAction struct {
	Command, Title, Key string
}

func (s *EditorSession) Ref() ExtensionRef { return s.ref }

// SurfaceActions does not activate a provider to populate a menu.
func (m *Manager) SurfaceActions(req SurfaceCommand) []SurfaceAction {
	r := m.snapshot()
	p := r.plugins[req.Ref.PluginID]
	if p == nil || req.Ref.Generation != p.generation || !p.trusted || !m.current(p) {
		return nil
	}
	caps := m.hostCapabilities
	if req.Location == "files.context" {
		if req.Session != nil || req.ViewID != "" || req.Ref.Point != "editors" || !slices.ContainsFunc(r.MatchEditors(req.Filename), func(e Registration[gp.EditorContribution]) bool { return e.ExtensionRef == req.Ref }) {
			return nil
		}
		if _, err := r.selectProviderWithPreference(req.Ref, true, caps, m.rendererPreferenceFor(req.Ref)); err != nil {
			return nil
		}
	} else {
		s := req.Session
		if s == nil || s.manager != m || s.ref != req.Ref || !s.Alive() || !gp.ValidSurfaceID(req.ViewID) {
			return nil
		}
		caps = s.caps
	}
	var items []SurfaceAction
	add := func(id, key string) {
		if cmd, ok := r.Commands.Lookup(p.manifest.ID, id); ok {
			items = append(items, SurfaceAction{Command: id, Title: cmd.Value.Title, Key: key})
		}
	}
	if req.Location == "keybinding" && slices.Contains(caps, gp.CapabilityKeybindings) {
		for _, k := range p.manifest.Contributes.Keybindings {
			if k.Target == req.Ref.ID {
				add(k.Command, k.Key)
			}
		}
	} else if slices.Contains(caps, gp.CapabilityMenus) {
		for _, v := range p.manifest.Contributes.Menus {
			if v.Target == req.Ref.ID && v.Location == req.Location {
				add(v.Command, "")
			}
		}
	}
	return items
}

func (m *Manager) RunSurfaceCommand(ctx context.Context, req SurfaceCommand) (gp.ActionExecuteResult, error) {
	var empty gp.ActionExecuteResult
	if !slices.ContainsFunc(m.SurfaceActions(req), func(a SurfaceAction) bool { return a.Command == req.Command }) {
		return empty, errors.New("unavailable surface command")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r := m.snapshot()
	p := r.plugins[req.Ref.PluginID]
	if p == nil || p.generation != req.Ref.Generation {
		return empty, errInstanceRetired
	}
	a := gp.ActionExecuteParams{ActionID: req.Command, Context: &gp.ActionContext{ProviderID: req.Ref.ID}}
	if s := req.Session; s != nil {
		s.mu.Lock()
		_, valid := s.views[req.ViewID]
		s.mu.Unlock()
		if !valid || s.owner != p || !s.Alive() {
			return empty, errInstanceRetired
		}
		a.Context.SessionID, a.Context.DocumentID, a.Context.ViewID = s.id, s.documentID, req.ViewID
	} else if _, err := m.ActivateProvider(ctx, req.Ref, true); err != nil {
		return empty, err
	}
	inst := p.instance
	inst.mu.Lock()
	cmd := inst.cmd
	capability := gp.CapabilityMenus
	if req.Location == "keybinding" {
		capability = gp.CapabilityKeybindings
	}
	ok := cmd != nil && inst.activeLocked(cmd) && slices.Contains(inst.capabilities, capability) && (req.Session == nil || req.Session.cmd == cmd)
	inst.mu.Unlock()
	if !ok || !m.current(p) {
		return empty, errors.New("command capability unavailable")
	}
	var result gp.ActionExecuteResult
	if err := inst.callProcess(ctx, cmd, gp.MethodActionExecute, a, &result, nil); err != nil {
		return empty, err
	}
	if !m.current(p) || req.Session != nil && !req.Session.Alive() {
		return empty, errInstanceRetired
	}
	if target := result.OpenSurface; target != nil {
		_, panel := r.Panels.Lookup(p.manifest.ID, target.ProviderID)
		editor := req.Location == "files.context" && slices.ContainsFunc(r.MatchEditors(req.Filename), func(e Registration[gp.EditorContribution]) bool {
			return e.PluginID == p.manifest.ID && e.ID == target.ProviderID
		})
		if !panel && !editor {
			return empty, errors.New("unrelated surface target")
		}
	}
	// This routing path never inherits v1's clipboard, URL or workflow actions.
	return gp.ActionExecuteResult{Toast: result.Toast, ToastTone: result.ToastTone, OpenSurface: result.OpenSurface}, nil
}
