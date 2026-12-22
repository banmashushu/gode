package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"time"

	gp "gode/pkg/godeplugin"
)

// Data is the host's verified disk snapshot for a clean document and the
// last confirmed recovery image for a dirty one. No file handle is delegated.
type MigrationSource struct {
	Data  []byte
	Dirty bool
}
type RestoredSurface struct {
	Session *EditorSession
	Views   map[string]gp.ViewResult
	Dirty   bool
	page    *WebResources
}

func (tx *DevelopmentChange) Restore(ctx context.Context, old *EditorSession, source MigrationSource) (result *RestoredSurface, err error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done || tx.sealed || !tx.live() || old == nil || old.owner != tx.old || old.manager != tx.manager || tx.moves[old] != nil || !old.Alive() {
		return nil, ErrDevelopmentRestore
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if old.closed || old.batch != nil || len(old.views) == 0 || old.frozen.Swap(true) {
		return nil, ErrReloadBusy
	}
	old.cancelPageReadsLocked("")
	defer func() {
		if result == nil {
			old.frozen.Store(false)
		}
	}()
	if source.Dirty && (old.panel || old.readOnly || old.owner.manifest.Version != tx.candidate.manifest.Version) {
		return nil, ErrDevelopmentCompatibility
	}
	ref := old.ref
	ref.Generation = tx.candidate.generation
	selection, err := tx.registry.selectProviderWithPreference(ref, old.readOnly, tx.candidate.instance.providerCapabilities(ref), tx.manager.rendererPreferenceFor(ref))
	if err != nil || selection.Renderer.Kind != old.Renderer() || old.readOnly != (selection.Mode == "read") || old.panel != (selection.Mode == "panel") {
		return nil, ErrDevelopmentCompatibility
	}
	if !old.panel {
		editor, err := tx.registry.ResolveEditor(old.sourceName, EditorSelection{Explicit: ref.QualifiedID()})
		if err != nil || editor.ExtensionRef != ref || editor.Value.Source != old.sourceKind || len(source.Data) > gp.MaxDocumentBytes {
			return nil, ErrDevelopmentCompatibility
		}
	} else {
		prev, _ := tx.manager.snapshot().Panels.Lookup(ref.PluginID, ref.ID)
		next, ok := tx.registry.Panels.Lookup(ref.PluginID, ref.ID)
		if !ok || prev.Value.Location != next.Value.Location {
			return nil, ErrDevelopmentCompatibility
		}
	}
	if source.Dirty {
		if err = old.verifyImageLocked(ctx, source.Data); err != nil {
			return nil, ErrDevelopmentRestore
		}
	}
	if tx.pagesOnly {
		v := &RestoredSurface{Session: old, Dirty: source.Dirty, Views: maps.Clone(old.views)}
		if old.web != nil {
			v.page, err = readPageResources(tx.staged.dir, tx.staged.build.web, tx.candidate.manifest, selection.Renderer)
			if err != nil {
				return nil, ErrDevelopmentRestore
			}
		}
		tx.moves[old] = v
		return v, nil
	}
	var metadata *gp.Source
	if !old.panel {
		metadata = &gp.Source{DocumentID: randomHex(16), Name: old.sourceName, Kind: old.sourceKind, Size: int64(len(source.Data)), SHA256: digest(source.Data)}
	}
	next, err := tx.manager.openBound(ctx, tx.registry, ref, selection.Mode, metadata, source.Data, true)
	if err != nil {
		return nil, ErrDevelopmentRestore
	}
	defer func() {
		if result == nil {
			next.Retire()
		}
	}()
	views := make(map[string]gp.ViewResult, len(old.views))
	for _, id := range slices.Sorted(maps.Keys(old.views)) {
		fresh, err := next.restoreView(ctx, id, old, old.views[id])
		if err != nil {
			return nil, ErrDevelopmentRestore
		}
		views[id] = fresh
	}
	if source.Dirty {
		next.mu.Lock()
		err = next.verifyImageLocked(ctx, source.Data)
		next.mu.Unlock()
		if err != nil {
			return nil, ErrDevelopmentRestore
		}
	}
	v := &RestoredSurface{Session: next, Views: views, Dirty: source.Dirty}
	tx.moves[old] = v
	return v, nil
}
func (s *EditorSession) verifyImageLocked(ctx context.Context, src []byte) error {
	ok, err := s.writeLocked(ctx, "backup", func(data []byte) error {
		if !bytes.Equal(data, src) {
			return ErrDevelopmentRestore
		}
		return nil
	})
	if err != nil || !ok {
		return ErrDevelopmentRestore
	}
	return nil
}

func controlByID(root *gp.Node, id string) *gp.Node {
	if root == nil || root.ID == id {
		return root
	}
	for i := range root.Children {
		if n := controlByID(&root.Children[i], id); n != nil {
			return n
		}
	}
	return nil
}

// Restore only non-writing view choices through the normal, negotiated
// event schema. Never replay an edit, a button press, or a page message.
func (s *EditorSession) restoreView(ctx context.Context, id string, prior *EditorSession, previous gp.ViewResult) (gp.ViewResult, error) {
	current, err := s.View(ctx, id)
	if err != nil {
		return gp.ViewResult{}, err
	}
	initial := s.State()
	replay := func(key, typ string, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		req := gp.EventRequest{ViewID: id, ViewVersion: current.ViewVersion, BaseRevision: current.Revision, Type: typ, NodeID: key, Payload: payload}
		s.mu.Lock()
		ack, err := s.eventLocked(ctx, req)
		s.mu.Unlock()
		if err != nil || ack.State != initial || len(ack.RequestedEffects()) != 0 {
			return ErrDevelopmentRestore
		}
		current, err = s.View(ctx, id)
		return err
	}
	// Later events can change sibling controls (or clear an earlier sort).
	// Check the final tree, not just an RPC acknowledgement.
	choices := make(map[*gp.Node]string)
	var visit func(*gp.Node) error
	visit = func(old *gp.Node) error {
		if old == nil {
			return nil
		}
		var n *gp.Node
		if old.Type == "tabs" || old.Type == "grid" {
			n = controlByID(current.Root, old.ID)
			if n == nil || n.Type != old.Type {
				return ErrDevelopmentRestore
			}
			choices[old] = ""
		}
		switch old.Type {
		case "tabs":
			if n.Props.Selected != old.Props.Selected {
				if err := replay(n.ID, "select", map[string]string{"id": old.Props.Selected}); err != nil {
					return err
				}
			}
		case "grid":
			if old.Props.SortColumn != "" {
				column, err := resolveSortColumn(ctx, prior, s, id, old.ID, old.Props.SortColumn, previous, current)
				if err != nil {
					return err
				}
				choices[old] = column
				if n.Props.SortColumn != column || n.Props.SortDirection != old.Props.SortDirection {
					if err := replay(n.ID, "grid.sort", gp.GridSort{ColumnID: column, Direction: old.Props.SortDirection}); err != nil {
						return err
					}
				}
			} else if n.Props.SortColumn != "" {
				if err := replay(n.ID, "grid.sort", gp.GridSort{ColumnID: n.Props.SortColumn, Direction: "none"}); err != nil {
					return err
				}
			}
			n = controlByID(current.Root, old.ID)
			if n == nil || n.Type != "grid" {
				return ErrDevelopmentRestore
			}
			if n.Props.Filter != old.Props.Filter {
				if err := replay(n.ID, "grid.filter", gp.GridFilter{Query: old.Props.Filter}); err != nil {
					return err
				}
			}
		}
		for i := range old.Children {
			if err := visit(&old.Children[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(previous.Root); err != nil {
		return gp.ViewResult{}, err
	}
	for old, column := range choices {
		n := controlByID(current.Root, old.ID)
		if n == nil || n.Type != old.Type {
			return gp.ViewResult{}, ErrDevelopmentRestore
		}
		if old.Type == "tabs" && n.Props.Selected != old.Props.Selected {
			return gp.ViewResult{}, ErrDevelopmentRestore
		}
		if old.Type == "grid" && (n.Props.SortColumn != column || n.Props.Filter != old.Props.Filter ||
			column != "" && n.Props.SortDirection != old.Props.SortDirection) {
			return gp.ViewResult{}, ErrDevelopmentRestore
		}
	}
	return current, nil
}

// Grid IDs are scoped to a session. After inserting or deleting a column,
// the same ID can refer to a different field in the freshly opened snapshot.
// Compare the ordered header layout and use the candidate's ID at the
// matching position. Never guess between ambiguous or changed columns.
func resolveSortColumn(ctx context.Context, old, next *EditorSession, view, node, sorted string, previous, current gp.ViewResult) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Both sessions are frozen for this transaction. The old session's
	// mutation gate is already held and the candidate is still private.
	page := func(s *EditorSession, v gp.ViewResult, offset int) (gp.RangeResult, error) {
		req := gp.RangeRequest{SessionID: s.id, ViewID: view, NodeID: node, Revision: v.Revision, ViewVersion: v.ViewVersion, Col: offset, Rows: 1, Cols: gp.MaxGridCols}
		if !s.frozen.Load() || !s.grid || gp.ValidateGridQuery(v.Root, req) != nil {
			return gp.RangeResult{}, ErrDevelopmentRestore
		}
		var raw json.RawMessage
		if err := s.call(ctx, gp.MethodSurfaceQuery, req, &raw); err != nil {
			return gp.RangeResult{}, err
		}
		return gp.DecodeRangeResult(req, raw)
	}
	total := -1
	var target string
	var title [sha256.Size]byte
	// Keep only fixed-size fingerprints across pages. A page may include
	// megabytes of title text. IDs are validated within a single page by
	// the SDK, but a candidate must also identify the column across pages.
	counts := make(map[[sha256.Size]byte]int)
	seen := make(map[string]bool)
	for offset := 0; total < 0 || offset < total; offset += gp.MaxGridCols {
		left, err := page(old, previous, offset)
		if err != nil {
			return "", err
		}
		right, err := page(next, current, offset)
		if err != nil {
			return "", err
		}
		if total < 0 {
			total = left.TotalCols
		}
		if total != left.TotalCols || total != right.TotalCols || len(left.Columns) != len(right.Columns) {
			return "", ErrDevelopmentRestore
		}
		for i, col := range left.Columns {
			peer := right.Columns[i]
			if col.Title != peer.Title || seen[peer.ID] {
				return "", ErrDevelopmentRestore
			}
			seen[peer.ID] = true
			key := sha256.Sum256([]byte(col.Title))
			counts[key]++
			if col.ID == sorted {
				if target != "" {
					return "", ErrDevelopmentRestore
				}
				target, title = peer.ID, key
			}
		}
	}
	if target == "" || counts[title] != 1 {
		return "", ErrDevelopmentRestore
	}
	return target, nil
}
