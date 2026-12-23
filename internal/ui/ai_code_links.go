package ui

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gode/internal/engine"
)

const (
	aiCodeLinkLimit = 4096
	// aiCodeLinkDiskTTL bounds how long an answer that came from the disk,
	// which changes without a notification, is reused.
	aiCodeLinkDiskTTL = 2 * time.Second
)

var aiCodeLinkRe = regexp.MustCompile(`^([A-Za-z0-9_./@-]+\.[A-Za-z0-9]+)(?::(\d+)(?::(\d+))?)?$`)

// aiCodeLinkCache remembers where the inline code of the AI chat links to.
// MyGo asks again for every code span of every message on each frame, so
// walking the workspace file list there made long conversations take hundreds
// of milliseconds a frame. Used on the UI thread only.
type aiCodeLinkCache struct {
	// first and count identify the file list indexed: a.files is replaced
	// whole, never edited in place.
	first   *engine.FileEntry
	count   int
	byBase  map[string][]string // slash-separated relative paths by base name, in list order
	entries map[string]aiCodeLinkEntry
}

type aiCodeLinkEntry struct {
	link    string    // "" when the code is no link
	expires time.Time // zero while the file list alone decided
}

func (c *aiCodeLinkCache) sync(files []engine.FileEntry) {
	var first *engine.FileEntry
	if len(files) > 0 {
		first = &files[0]
	}
	if c.entries != nil && c.first == first && c.count == len(files) {
		return
	}
	byBase := make(map[string][]string, len(files))
	for i := range files {
		rel := filepath.ToSlash(files[i].RelPath)
		base := path.Base(rel)
		byBase[base] = append(byBase[base], rel)
	}
	*c = aiCodeLinkCache{first: first, count: len(files), byBase: byBase, entries: make(map[string]aiCodeLinkEntry)}
}

func (c *aiCodeLinkCache) store(code string, entry aiCodeLinkEntry) {
	if len(c.entries) >= aiCodeLinkLimit {
		clear(c.entries)
	}
	// Avoid retaining the whole message through a substring.
	c.entries[strings.Clone(code)] = entry
}

func (a *App) resolveAICodeLink(code string) (string, bool) {
	if a.eng == nil || a.foreignSchedulePreview() {
		return "", false
	}
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 220 || strings.ContainsAny(code, " \t\n\r") {
		return "", false
	}
	cache := &a.ai.codeLinks
	cache.sync(a.files)
	entry, ok := cache.entries[code]
	if !ok || (!entry.expires.IsZero() && !time.Now().Before(entry.expires)) {
		entry = a.lookupAICodeLink(code)
		cache.store(code, entry)
	}
	return entry.link, entry.link != ""
}

func (a *App) lookupAICodeLink(code string) aiCodeLinkEntry {
	m := aiCodeLinkRe.FindStringSubmatch(code)
	if len(m) == 0 {
		return aiCodeLinkEntry{}
	}
	filePart := m[1]
	cleanPart := filepath.ToSlash(strings.TrimPrefix(filePart, "./"))
	// Match against indexed workspace files (exact relative path or "/suffix" path)
	// so dotted Go identifiers like `fmt.Println`, `ctx.Err`, or `a.ai.show` are never
	// mistakenly turned into clickable file links.
	for _, rel := range a.ai.codeLinks.byBase[path.Base(cleanPart)] {
		if rel != cleanPart && !strings.HasSuffix(rel, "/"+cleanPart) {
			continue
		}
		target := rel
		if m[2] != "" {
			target += ":" + m[2]
			if m[3] != "" {
				target += ":" + m[3]
			}
		}
		return aiCodeLinkEntry{link: "gode-file://" + target}
	}
	// Fall back to explicit path check only when filePart contains a path separator
	// and actually exists on disk (e.g. files outside a.files walk cap).
	if !strings.Contains(cleanPart, "/") {
		return aiCodeLinkEntry{}
	}
	entry := aiCodeLinkEntry{expires: time.Now().Add(aiCodeLinkDiskTTL)}
	if abs, _, err := a.eng.ResolvePath(filePart); err == nil {
		if info, sErr := os.Stat(abs); sErr == nil && !info.IsDir() {
			entry.link = "gode-file://" + code
		}
	}
	return entry
}
