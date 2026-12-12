package deps

import (
	"archive/zip"
	"container/list"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	// ZipURIScheme is the URI prefix used for virtual read-only files inside archives.
	ZipURIScheme = "zip://"

	// MaxZipReadBytes is the maximum file size ReadZipFile will read from an archive (10 MiB).
	MaxZipReadBytes int64 = 10 << 20

	zipCacheMaxEntries = 32
)

// Sentinel errors returned by zip virtual filesystem helpers.
var (
	ErrInvalidZipURI   = errors.New("deps: invalid zip URI")
	ErrZipFileTooLarge = errors.New("deps: zip entry exceeds maximum read size")
)

// ZipDirEntry describes an immediate child (file or synthesized directory) inside a zip archive.
type ZipDirEntry struct {
	Name      string `json:"name"`
	InnerPath string `json:"inner_path"`
	IsDir     bool   `json:"is_dir"`
	Size      int64  `json:"size"`
}

// IsZipURI reports whether s uses the zip:// virtual URI scheme.
func IsZipURI(s string) bool {
	return strings.HasPrefix(s, ZipURIScheme)
}

// FormatZipURI constructs a canonical zip:// URI for innerPath inside archivePath.
func FormatZipURI(archivePath, innerPath string) string {
	cleanArchive := filepath.ToSlash(filepath.Clean(archivePath))
	normInner := strings.ReplaceAll(innerPath, `\`, "/")
	cleanInner := strings.TrimPrefix(path.Clean("/"+normInner), "/")
	return ZipURIScheme + cleanArchive + "!" + cleanInner
}

// ParseZipURI parses a zip:// URI into its host archive path and normalized inner archive path.
// It rejects malformed URIs and any path traversal ("..") segments in the inner path.
func ParseZipURI(uri string) (archivePath, innerPath string, ok bool) {
	if !IsZipURI(uri) || strings.ContainsRune(uri, '\x00') {
		return "", "", false
	}
	rest := uri[len(ZipURIScheme):]
	bangIdx := strings.IndexByte(rest, '!')
	if bangIdx <= 0 {
		return "", "", false
	}
	rawArchive := rest[:bangIdx]
	rawInner := rest[bangIdx+1:]

	if hasTraversalSegment(rawInner) {
		return "", "", false
	}
	normInner := strings.ReplaceAll(rawInner, `\`, "/")
	cleanedInner := strings.TrimPrefix(path.Clean("/"+normInner), "/")
	if cleanedInner == ".." || strings.HasPrefix(cleanedInner, "../") {
		return "", "", false
	}

	cleanedArchive := filepath.Clean(filepath.FromSlash(rawArchive))
	if cleanedArchive == "" || cleanedArchive == "." {
		return "", "", false
	}
	return cleanedArchive, cleanedInner, true
}

func hasTraversalSegment(p string) bool {
	if p == "" {
		return false
	}
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

type zipCacheKey struct {
	path    string
	modTime int64
	size    int64
}

type zipIndex struct {
	dirs map[string][]ZipDirEntry
}

type zipCacheItem struct {
	key zipCacheKey
	idx *zipIndex
}

type zipIndexCache struct {
	mu      sync.Mutex
	maxSize int
	order   *list.List
	items   map[zipCacheKey]*list.Element
}

func newZipIndexCache(maxSize int) *zipIndexCache {
	if maxSize <= 0 {
		maxSize = zipCacheMaxEntries
	}
	return &zipIndexCache{
		maxSize: maxSize,
		order:   list.New(),
		items:   make(map[zipCacheKey]*list.Element, maxSize),
	}
}

func (c *zipIndexCache) get(key zipCacheKey) (*zipIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*zipCacheItem).idx, true
	}
	return nil, false
}

func (c *zipIndexCache) put(key zipCacheKey, idx *zipIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		elem.Value.(*zipCacheItem).idx = idx
		c.order.MoveToFront(elem)
		return
	}
	// Evict any stale entries referring to the same archive path with older mtime/size.
	for k, elem := range c.items {
		if k.path == key.path {
			c.order.Remove(elem)
			delete(c.items, k)
		}
	}
	elem := c.order.PushFront(&zipCacheItem{key: key, idx: idx})
	c.items[key] = elem
	for c.order.Len() > c.maxSize {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*zipCacheItem).key)
	}
}

func (c *zipIndexCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

func (c *zipIndexCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	c.items = make(map[zipCacheKey]*list.Element, c.maxSize)
}

var defaultZipCache = newZipIndexCache(zipCacheMaxEntries)

// ListZipDir returns the immediate children inside dirPrefix of archivePath, sorted with
// directories first and then alphabetically by Name. Virtual intermediate directories are
// synthesized automatically even when the archive omits explicit directory entries.
func ListZipDir(archivePath, dirPrefix string) ([]ZipDirEntry, error) {
	if hasTraversalSegment(dirPrefix) {
		return nil, fmt.Errorf("%w: invalid directory prefix %q", ErrInvalidZipURI, dirPrefix)
	}
	cleanArchive := filepath.Clean(archivePath)
	if cleanArchive == "" || cleanArchive == "." {
		return nil, fmt.Errorf("%w: empty archive path", ErrInvalidZipURI)
	}

	idx, err := loadZipIndex(cleanArchive)
	if err != nil {
		return nil, err
	}

	normPrefix := normalizeZipDirPrefix(dirPrefix)
	entries, ok := idx.dirs[normPrefix]
	if !ok {
		return nil, fmt.Errorf("deps: directory %q not found in %s: %w", normPrefix, cleanArchive, fs.ErrNotExist)
	}
	out := make([]ZipDirEntry, len(entries))
	copy(out, entries)
	return out, nil
}

func normalizeZipDirPrefix(dirPrefix string) string {
	norm := strings.ReplaceAll(dirPrefix, `\`, "/")
	norm = strings.Trim(norm, "/")
	if norm == "" || norm == "." {
		return ""
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+norm), "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func loadZipIndex(cleanArchive string) (*zipIndex, error) {
	info, err := os.Stat(cleanArchive)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("deps: %s is a directory, not a zip archive", cleanArchive)
	}

	key := zipCacheKey{
		path:    cleanArchive,
		modTime: info.ModTime().UnixNano(),
		size:    info.Size(),
	}
	if idx, ok := defaultZipCache.get(key); ok {
		return idx, nil
	}

	idx, err := buildZipIndex(cleanArchive)
	if err != nil {
		return nil, err
	}
	defaultZipCache.put(key, idx)
	return idx, nil
}

func buildZipIndex(cleanArchive string) (*zipIndex, error) {
	r, err := zip.OpenReader(cleanArchive)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	dirMap := map[string]map[string]ZipDirEntry{
		"": {},
	}

	ensureDir := func(dirPath string) {
		if dirPath == "" {
			return
		}
		cur := dirPath
		for cur != "" {
			if _, ok := dirMap[cur]; !ok {
				dirMap[cur] = map[string]ZipDirEntry{}
			}
			parent := path.Dir(cur)
			if parent == "." {
				parent = ""
			}
			if _, ok := dirMap[parent]; !ok {
				dirMap[parent] = map[string]ZipDirEntry{}
			}
			name := path.Base(cur)
			dirMap[parent][name] = ZipDirEntry{
				Name:      name,
				InnerPath: cur,
				IsDir:     true,
				Size:      0,
			}
			cur = parent
		}
	}

	for _, f := range r.File {
		raw := strings.ReplaceAll(f.Name, `\`, "/")
		if hasTraversalSegment(raw) {
			continue
		}
		isDir := strings.HasSuffix(raw, "/") || f.FileInfo().IsDir()
		trimmed := strings.Trim(raw, "/")
		if trimmed == "" || trimmed == "." {
			continue
		}
		cleaned := strings.TrimPrefix(path.Clean("/"+trimmed), "/")
		if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			continue
		}

		if isDir {
			ensureDir(cleaned)
			continue
		}

		parent := path.Dir(cleaned)
		if parent == "." {
			parent = ""
		}
		if parent != "" {
			ensureDir(parent)
		}
		if _, ok := dirMap[parent]; !ok {
			dirMap[parent] = map[string]ZipDirEntry{}
		}
		name := path.Base(cleaned)
		// Preserve directory entry if a malformed archive contains both a dir and a file of the same name.
		if existing, exists := dirMap[parent][name]; exists && existing.IsDir {
			continue
		}
		dirMap[parent][name] = ZipDirEntry{
			Name:      name,
			InnerPath: cleaned,
			IsDir:     false,
			Size:      int64(f.UncompressedSize64),
		}
	}

	dirs := make(map[string][]ZipDirEntry, len(dirMap))
	for dirPath, children := range dirMap {
		list := make([]ZipDirEntry, 0, len(children))
		for _, entry := range children {
			list = append(list, entry)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].IsDir != list[j].IsDir {
				return list[i].IsDir
			}
			return list[i].Name < list[j].Name
		})
		dirs[dirPath] = list
	}
	return &zipIndex{dirs: dirs}, nil
}

// ReadZipFile reads the file identified by a zip:// URI without extracting the archive to disk.
// Files larger than MaxZipReadBytes return ErrZipFileTooLarge.
func ReadZipFile(uri string) ([]byte, error) {
	archivePath, innerPath, ok := ParseZipURI(uri)
	if !ok || innerPath == "" {
		return nil, fmt.Errorf("%w: %q", ErrInvalidZipURI, uri)
	}

	r, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	for _, f := range r.File {
		raw := strings.ReplaceAll(f.Name, `\`, "/")
		if hasTraversalSegment(raw) {
			continue
		}
		isDir := strings.HasSuffix(raw, "/") || f.FileInfo().IsDir()
		cleaned := strings.TrimPrefix(path.Clean("/"+strings.Trim(raw, "/")), "/")
		if cleaned != innerPath {
			continue
		}
		if isDir {
			return nil, fmt.Errorf("deps: zip entry %q in %s is a directory", innerPath, archivePath)
		}
		if f.UncompressedSize64 > uint64(MaxZipReadBytes) {
			return nil, fmt.Errorf("%w: %s (%d bytes)", ErrZipFileTooLarge, innerPath, f.UncompressedSize64)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, MaxZipReadBytes+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if int64(len(data)) > MaxZipReadBytes {
			return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrZipFileTooLarge, innerPath, MaxZipReadBytes)
		}
		return data, nil
	}

	return nil, fmt.Errorf("deps: entry %q not found in %s: %w", innerPath, archivePath, fs.ErrNotExist)
}
