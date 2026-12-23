package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
)

const (
	themeKey             = "theme"
	recentWorkspacesKey  = "recent_workspaces"
	managedMCPServersKey = "managed_mcp_servers"
	lspServersKey        = "lsp_servers"
)

// Baseline is the settings content a window last loaded or saved. SaveChanges
// compares against it to tell the window's own edits from old copies of
// preferences that another window has changed since.
type Baseline map[string]any

// edited stands in a Baseline for a value that has to be written in any case.
// It never equals a value decoded from JSON.
type edited struct{}

// MarkEdited returns the baseline with the value at path marked as changed by
// the window. The next SaveChanges writes it, or removes it if the window has
// none, even if the window held the same value before. Use it for a choice the
// user just made: another window may have saved a different one since.
func (b Baseline) MarkEdited(path ...string) Baseline {
	return b.with(edited{}, true, path)
}

// MarkSaved returns the baseline with the value at path taken from cfg. Use it
// when the window takes over a value that is already in the file, so that it
// does not count as the window's own edit.
func (b Baseline) MarkSaved(cfg Settings, path ...string) Baseline {
	saved, err := baselineOf(cfg)
	if err != nil {
		return b
	}
	var value any = map[string]any(saved)
	found := true
	for _, key := range path {
		obj, _ := value.(map[string]any)
		value, found = obj[key]
	}
	return b.with(value, found, path)
}

// with returns a copy with the value at path replaced, or removed if !present.
func (b Baseline) with(value any, present bool, path []string) Baseline {
	if len(path) == 0 {
		return b
	}
	out := maps.Clone(b)
	if out == nil {
		out = Baseline{}
	}
	key := path[0]
	switch {
	case len(path) > 1:
		child, _ := out[key].(map[string]any)
		out[key] = map[string]any(Baseline(child).with(value, present, path[1:]))
	case present:
		out[key] = value
	default:
		delete(out, key)
	}
	return out
}

// LoadWithBaseline reads settings like Load and returns the baseline for the
// window's first SaveChanges.
func LoadWithBaseline(path string) (Settings, Baseline) {
	cfg := Default()
	if data, err := os.ReadFile(normalizeSettingsPath(path)); err == nil {
		cfg = decodeSettings(data)
		if base, err := decodeBaseline(data); err == nil {
			return cfg, base
		}
	}
	// The content is unknown. Treat the defaults in memory as already saved,
	// so that they never replace settings that turn up later. SaveChanges
	// writes everything when there is still no file by then.
	base, err := baselineOf(cfg)
	if err != nil {
		return cfg, nil
	}
	return cfg, base
}

// SaveChanges writes the preferences in cfg that differ from base and leaves
// everything else in the file as it is now. That covers what other windows
// saved in the meantime, the managed MCP servers, which have their own
// transactional helpers, and fields this version does not know. It returns the
// baseline for the next save.
func SaveChanges(path string, base Baseline, cfg Settings) (Baseline, error) {
	path = normalizeSettingsPath(path)

	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	doc, err := readSettingsRawDocumentLocked(path)
	if err != nil {
		return nil, err
	}
	if !doc.existed {
		if err := ValidateManagedMCPServersForPersistence(cfg.AI.ManagedMCPServers); err != nil {
			return nil, err
		}
	}
	if _, saved := doc.root[themeKey]; !saved {
		// No window has saved here yet: the file is new, or was deleted and
		// only holds MCP servers. Write every preference.
		base = nil
	}
	mine, err := baselineOf(cfg)
	if err != nil {
		return nil, err
	}
	rawDisk, err := json.Marshal(doc.root)
	if err != nil {
		return nil, err
	}
	disk, err := decodeObject(rawDisk)
	if err != nil {
		return nil, err
	}

	merged := mergeEdits(base, mine, disk, false)
	mergeRecentWorkspaces(merged, base, mine, disk)
	if ai, ok := merged["ai"].(map[string]any); ok {
		switch {
		case !doc.existed && len(cfg.AI.ManagedMCPServers) > 0:
			ai[managedMCPServersKey] = cfg.AI.ManagedMCPServers
		case len(doc.managed) == 0:
			delete(ai, managedMCPServersKey)
		}
	}

	out, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, append(out, '\n'), doc.perm); err != nil {
		return nil, err
	}
	return mine, nil
}

func (s Settings) withAutoSaveSynced() Settings {
	if s.AutoSaveMode != "" {
		s.AutoSave = s.EffectiveAutoSaveMode() != "off"
	} else if s.AutoSave {
		s.AutoSaveMode = "afterDelay"
	} else {
		s.AutoSaveMode = "off"
	}
	return s
}

// mergeEdits applies what changed between base and mine to disk. Objects are
// merged field by field and lists of records by their id. Any other value is
// replaced whole.
//
// With records set, every value is an entry such as an AI preset or a language
// server, which is useless in part. It is only merged if this window, its
// baseline and the file all have it. Otherwise it is added, brought back or
// deleted as a whole.
func mergeEdits(base, mine, disk map[string]any, records bool) map[string]any {
	out := maps.Clone(disk)
	if out == nil {
		out = map[string]any{}
	}
	edit := func(key string) {
		was, had := base[key]
		now, has := mine[key]
		if had == has && reflect.DeepEqual(was, now) {
			return
		}
		cur, onDisk := disk[key]
		var merged any
		var empty, ok bool
		allNull := was == nil && now == nil && cur == nil
		if !allNull && (!records || had && has && onDisk) {
			merged, empty, ok = mergeObjects(key, was, now, cur)
			if !ok {
				merged, empty, ok = mergeRecordLists(was, now, cur)
			}
		}
		switch {
		case ok && (has || !empty):
			// An empty map or list is left out of the JSON, so a missing key
			// means no entries, not that all of them should go.
			out[key] = merged
		case !ok && has:
			out[key] = now
		default:
			delete(out, key)
		}
	}
	for key := range mine {
		edit(key)
	}
	for key := range base {
		if _, done := mine[key]; !done {
			edit(key)
		}
	}
	return out
}

func mergeObjects(key string, was, now, cur any) (merged any, empty, ok bool) {
	wasObj, ok1 := orEmpty[map[string]any](was)
	nowObj, ok2 := orEmpty[map[string]any](now)
	curObj, ok3 := orEmpty[map[string]any](cur)
	if !ok1 || !ok2 || !ok3 {
		return nil, false, false
	}
	obj := mergeEdits(wasObj, nowObj, curObj, key == lspServersKey)
	return obj, len(obj) == 0, true
}

// mergeRecordLists merges lists whose items all have a unique "id". It keeps
// the order in the file and adds this window's new items at the end.
func mergeRecordLists(was, now, cur any) (merged any, empty, ok bool) {
	_, wasByID, ok1 := recordsByID(was)
	nowIDs, nowByID, ok2 := recordsByID(now)
	curIDs, curByID, ok3 := recordsByID(cur)
	if !ok1 || !ok2 || !ok3 {
		return nil, false, false
	}
	byID := mergeEdits(wasByID, nowByID, curByID, true)
	list := make([]any, 0, len(byID))
	for _, id := range curIDs {
		if item, kept := byID[id]; kept {
			list = append(list, item)
		}
	}
	for _, id := range nowIDs {
		if _, listed := curByID[id]; listed {
			continue
		}
		if item, kept := byID[id]; kept {
			list = append(list, item)
		}
	}
	return list, len(list) == 0, true
}

func recordsByID(v any) (ids []string, byID map[string]any, ok bool) {
	list, ok := orEmpty[[]any](v)
	if !ok {
		return nil, nil, false
	}
	byID = make(map[string]any, len(list))
	for _, item := range list {
		record, _ := item.(map[string]any)
		id, _ := record["id"].(string)
		if _, dup := byID[id]; dup || id == "" {
			return nil, nil, false
		}
		ids = append(ids, id)
		byID[id] = item
	}
	return ids, byID, true
}

// orEmpty reads v as a T. A missing or null value counts as an empty one.
func orEmpty[T any](v any) (value T, ok bool) {
	if v == nil {
		return value, true
	}
	value, ok = v.(T)
	return value, ok
}

// mergeRecentWorkspaces combines the lists entry by entry, because every
// window adds the project it opens.
func mergeRecentWorkspaces(merged, base, mine, disk map[string]any) {
	was := stringItems(base[recentWorkspacesKey])
	now := stringItems(mine[recentWorkspacesKey])
	cur := stringItems(disk[recentWorkspacesKey])
	if slices.Equal(was, now) {
		if list, ok := disk[recentWorkspacesKey]; ok {
			merged[recentWorkspacesKey] = list
		}
		return
	}
	var out []string
	if len(now) > 0 {
		out = append(out, now[0]) // the project this window just opened
	}
	for _, ws := range cur { // added by other windows
		if !slices.Contains(was, ws) && !slices.Contains(now, ws) {
			out = append(out, ws)
		}
	}
	for i, ws := range now { // still listed, or new from this window
		if i > 0 && (slices.Contains(cur, ws) || !slices.Contains(was, ws)) {
			out = append(out, ws)
		}
	}
	if len(out) == 0 {
		delete(merged, recentWorkspacesKey)
		return
	}
	merged[recentWorkspacesKey] = out[:min(len(out), maxRecentWorkspaces)]
}

func stringItems(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// baselineOf returns cfg the way it is stored, without the managed servers.
func baselineOf(cfg Settings) (Baseline, error) {
	cfg.AI.ManagedMCPServers = nil
	data, err := json.Marshal(cfg.withAutoSaveSynced())
	if err != nil {
		return nil, err
	}
	return decodeObject(data)
}

// decodeBaseline reads a settings file and leaves out what SaveChanges must
// never treat as an edit: unknown fields and the managed MCP servers.
func decodeBaseline(data []byte) (Baseline, error) {
	root, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	keepKnownKeys(root, reflect.TypeFor[Settings]())
	if ai, ok := root["ai"].(map[string]any); ok {
		keepKnownKeys(ai, reflect.TypeFor[AIAgentSettings]())
		delete(ai, managedMCPServersKey)
	}
	if plugins, ok := root["plugins"].(map[string]any); ok {
		keepKnownKeys(plugins, reflect.TypeFor[PluginSettings]())
	}
	return root, nil
}

func keepKnownKeys(obj map[string]any, t reflect.Type) {
	known := collectStructJSONKeys(t)
	maps.DeleteFunc(obj, func(key string, _ any) bool { return !known[key] })
}

func decodeObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	// Like json.Unmarshal, reject anything after the object.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("settings contain data after the JSON object")
	}
	if root == nil {
		return nil, fmt.Errorf("settings must be a JSON object")
	}
	return root, nil
}
