package plugins

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"gode/internal/fsident"
	gp "gode/pkg/godeplugin"
)

type workspaceMount struct {
	id, name, path, original string
	info                     os.FileInfo
}

type workspaceAccess struct {
	epoch     uint64
	roots     []string
	mounts    []workspaceMount
	storageID string
}

func (m *Manager) workspaceRoots() []string {
	if m.cfgProvider == nil {
		return nil
	}
	return m.cfgProvider.WorkspaceRoots()
}

func (m *Manager) primaryWorkspace() string {
	roots := m.workspaceRoots()
	if len(roots) == 0 {
		return ""
	}
	return filepath.Clean(roots[0])
}

// RefreshWorkspace revokes chooser tickets, cursors and directory scopes.
// A different primary project also needs fresh extension processes. An
// additional mount must not destroy an existing file editor's undo history.
func (m *Manager) RefreshWorkspace(newProject bool) {
	m.rootEpoch.Add(1)
	if newProject {
		m.Reload()
		return
	}
	for _, p := range m.snapshot().ordered {
		h := &p.hints
		h.mu.Lock()
		if len(h.views) > 0 {
			h.workspace = randomHex(16)
			h.replaceLocked()
		}
		h.mu.Unlock()
	}
}

func (s *EditorSession) bindWorkspace() {
	s.workspace.epoch = s.manager.rootEpoch.Load()
	roots := s.manager.workspaceRoots()
	s.workspace.roots = slices.Clone(roots)
	// The session does not expose these roots. IDs are deliberately different
	// for a second open, even in the same folder with the same provider.
	for _, raw := range roots {
		if !filepath.IsAbs(raw) {
			continue
		}
		real, err := filepath.EvalSymlinks(raw)
		if err != nil {
			continue
		}
		st, err := fsident.Stat(real)
		if err != nil || !st.IsDir() {
			continue
		}
		s.workspace.mounts = append(s.workspace.mounts, workspaceMount{id: randomHex(16), name: filepath.Base(real), path: real, original: filepath.Clean(raw), info: st})
	}
	if len(s.workspace.mounts) > 0 {
		s.workspace.storageID = digest([]byte(s.ref.PluginID + "\x00" + strings.Join(roots, "\x00")))
	}
}

func (s *EditorSession) workspaceCurrent() bool {
	return s.workspace.epoch == s.manager.rootEpoch.Load() && slices.Equal(s.workspace.roots, s.manager.workspaceRoots())
}

func (m workspaceMount) open() (*os.Root, error) {
	current, err := os.Stat(m.original)
	if err != nil || !os.SameFile(m.info, current) {
		return nil, os.ErrPermission
	}
	root, err := os.OpenRoot(m.path)
	if err != nil {
		return nil, err
	}
	st, err := root.Stat(".")
	if err != nil || !os.SameFile(m.info, st) {
		root.Close()
		return nil, os.ErrPermission
	}
	return root, nil
}

func (s *EditorSession) pickedIdentity(name string) (os.FileInfo, error) {
	real, err := filepath.EvalSymlinks(name)
	if err != nil {
		return nil, err
	}
	for _, mount := range s.workspace.mounts {
		rel, err := filepath.Rel(mount.path, real)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		// A selected path must be a member of this mount both lexically and
		// after link resolution. Never follow a selected link to a different file.
		if filepath.Join(mount.original, rel) != name && filepath.Join(mount.path, rel) != name {
			continue
		}
		root, err := mount.open()
		if err != nil {
			return nil, err
		}
		st, err := root.Lstat(rel)
		root.Close()
		if err == nil && st.Mode().IsRegular() {
			return st, nil
		}
	}
	return nil, os.ErrPermission
}

func (s *EditorSession) listWorkspace(ctx context.Context, e gp.Effect) (gp.WorkspaceList, error) {
	var out gp.WorkspaceList
	if !s.allowed(gp.CapabilityWorkspaceList, gp.PermissionWorkspaceRead) || e.Type != "workspace.list" ||
		e.Validate() != nil {
		return out, os.ErrPermission
	}
	entries := make([]gp.WorkspaceEntry, 0, len(s.workspace.mounts))
	if e.RootID == "" {
		for _, mount := range s.workspace.mounts {
			root, err := mount.open()
			if err != nil {
				return out, err
			}
			root.Close()
			entries = append(entries, gp.WorkspaceEntry{ID: mount.id, Name: mount.name, Kind: "root"})
		}
	} else {
		i := slices.IndexFunc(s.workspace.mounts, func(m workspaceMount) bool { return m.id == e.RootID })
		if i < 0 {
			return out, os.ErrPermission
		}
		var err error
		entries, err = s.workspace.mounts[i].entries(ctx, e.Path)
		if err != nil {
			return out, err
		}
	}
	if !s.allowed(gp.CapabilityWorkspaceList, gp.PermissionWorkspaceRead) {
		return out, os.ErrPermission
	}
	// A cursor is the previous entry's opaque ID in this session, root
	// and relative directory. A removal invalidates that continuation.
	if e.Cursor != "" {
		idx := slices.IndexFunc(entries, func(v gp.WorkspaceEntry) bool { return v.ID == e.Cursor })
		if idx < 0 {
			return out, os.ErrPermission
		}
		entries = entries[idx+1:]
	}
	limit := e.Limit
	if limit == 0 {
		limit = 50
	}
	if len(entries) > limit {
		entries = entries[:limit]
		out.Next = entries[limit-1].ID
	}
	out.Entries = slices.Clone(entries)
	return out, nil
}

func (m workspaceMount) entries(ctx context.Context, relative string) ([]gp.WorkspaceEntry, error) {
	root, err := m.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := "."
	if relative != "" {
		for _, part := range strings.Split(relative, "/") {
			if !visibleName(part) {
				return nil, os.ErrPermission
			}
			dir = filepath.Join(dir, part)
			st, err := root.Lstat(dir)
			if err != nil || !st.IsDir() {
				return nil, os.ErrPermission
			}
		}
	}
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries := make([]gp.WorkspaceEntry, 0)
	for scanned := 0; ; {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		batch, readErr := f.ReadDir(128)
		scanned += len(batch)
		if scanned > 50000 {
			return nil, errors.New("workspace directory limit exceeded")
		}
		for _, item := range batch {
			name := item.Name()
			if !visibleName(name) || item.Type()&os.ModeSymlink != 0 {
				continue
			}
			st, err := root.Lstat(filepath.Join(dir, name))
			if err != nil || (!st.Mode().IsRegular() && !st.IsDir()) {
				continue
			}
			id := digest([]byte(m.id + "\x00" + relative + "\x00" + name))[:32]
			entry := gp.WorkspaceEntry{ID: id, Name: name, Kind: "file", Size: st.Size()}
			if st.IsDir() {
				entry.Kind, entry.Size = "directory", 0
			}
			entries = append(entries, entry)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	slices.SortFunc(entries, func(a, b gp.WorkspaceEntry) int { return strings.Compare(a.Name, b.Name) })
	return entries, nil
}

func visibleName(name string) bool {
	return gp.ValidSurfaceID(name) && utf8.ValidString(name) && !strings.HasPrefix(name, ".") && !strings.ContainsAny(name, "\\/:")
}
