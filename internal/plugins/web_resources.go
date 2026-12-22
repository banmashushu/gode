package plugins

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	gp "gode/pkg/godeplugin"
)

func DesktopCapabilities(web bool) []string {
	caps := append(NativeEditorCapabilities(), gp.CapabilityProviders, gp.CapabilityPanel, gp.CapabilityEvents, gp.CapabilityMenus, gp.CapabilityKeybindings, gp.CapabilityWorkspaceList, gp.CapabilityWorkspacePick, gp.CapabilityStorage, gp.CapabilityAction, gp.CapabilityTabsClose)
	if web {
		caps = append(caps, gp.CapabilityWebView)
	}
	return caps
}

const (
	maxPageFiles = 128
	maxPageFile  = 4 << 20
	maxPageTotal = 16 << 20
)

var assetName = regexp.MustCompile(`^ui/([A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+([.][A-Za-z0-9_-]+)*[.](css|js|mjs|json|png|jpe?g|webp|gif|woff2)$`)

var pageTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8", ".json": "application/json",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif", ".woff2": "font/woff2",
}

// WebResources is an immutable snapshot specific to one renderer. Lookups
// never traverse the package tree in response to a page request.
type WebResources struct {
	entry string
	files map[string]string
}

func (p *WebResources) Entry() string { return p.entry }
func (p *WebResources) Lookup(name string) (data, mime string, ok bool) {
	if p == nil {
		return "", "", false
	}
	data, ok = p.files[name]
	if !ok {
		return "", "", false
	}
	return data, pageTypes[path.Ext(name)], true
}

func validatePageAssets(r gp.RendererSpec) error {
	if len(r.Entry) > 256 || len(r.Resources) >= maxPageFiles {
		return errors.New("page asset limit exceeded")
	}
	seen := make(map[string]bool, len(r.Resources))
	for _, name := range r.Resources {
		lower := strings.ToLower(name)
		if len(name) > 256 || !assetName.MatchString(name) || seen[lower] {
			return fmt.Errorf("invalid or duplicate page asset %q", name)
		}
		seen[lower] = true
	}
	return nil
}

func webPackage(dir string, mf gp.Manifest) (map[string]string, string, error) {
	names := map[string]bool{}
	add := func(rs []gp.RendererSpec) {
		for _, r := range rs {
			if r.Kind != "webview" {
				continue
			}
			names[r.Entry] = true
			for _, name := range r.Resources {
				names[name] = true
			}
		}
	}
	for _, e := range mf.Contributes.Editors {
		add(e.Renderers)
	}
	for _, p := range mf.Contributes.Panels {
		add(p.Renderers)
	}
	if len(names) == 0 {
		return nil, "", nil
	}
	if len(names) > maxPageFiles {
		return nil, "", errors.New("too many UI resources")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	files := make(map[string]string, len(names))
	hash := sha256.New()
	// Bind the per-provider allowlist, entry points and selectors as
	// well as the union of the resource files. Do not let a manifest
	// edit silently transfer another view's assets.
	if err := json.NewEncoder(hash).Encode(mf.Contributes); err != nil {
		return nil, "", err
	}
	left := maxPageTotal
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if (!pagePattern.MatchString(name) && !assetName.MatchString(name)) || len(name) > 256 {
			return nil, "", errors.New("invalid UI asset")
		}
		data, err := readPageFile(root, name, min(left, maxPageFile))
		if err != nil {
			return nil, "", fmt.Errorf("UI asset %q: %w", name, err)
		}
		left -= len(data)
		fmt.Fprintf(hash, "%d:%s:%x\n", len(name), name, sha256.Sum256(data))
		files[name] = string(data)
	}
	return files, fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func readPageFile(root *os.Root, name string, limit int) ([]byte, error) {
	prefix := ""
	var info os.FileInfo
	for _, part := range strings.Split(name, "/") {
		prefix = filepath.Join(prefix, part)
		var err error
		info, err = root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("UI asset contains a symbolic link")
		}
	}
	if info == nil || !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, errors.New("invalid or oversized UI asset")
	}
	f, err := root.Open(prefix)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, errors.New("UI asset changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit || int64(len(data)) != info.Size() {
		return nil, errors.New("inconsistent UI asset size")
	}
	if strings.HasPrefix(pageTypes[path.Ext(name)], "text/") && !utf8.Valid(data) {
		return nil, errors.New("UI source must be UTF-8")
	}
	return data, nil
}

func (p *catalogPlugin) pageResources(r gp.RendererSpec) (*WebResources, error) {
	if !p.trusted || !hasPermission(p.permissions, gp.PermissionWebView) || r.Kind != "webview" || p.webDigest == "" {
		return nil, errors.New("WebView is not approved")
	}
	dir, sum := p.pageSource()
	return readPageResources(dir, sum, p.manifest, r)
}

func readPageResources(dir, sum string, mf gp.Manifest, r gp.RendererSpec) (*WebResources, error) {
	all, hash, err := webPackage(dir, mf)
	if err != nil || hash != sum {
		return nil, errors.New("WebView assets changed, reinstall the approved package")
	}
	view := &WebResources{entry: r.Entry, files: map[string]string{}}
	for _, n := range append([]string{r.Entry}, r.Resources...) {
		v, ok := all[n]
		if !ok {
			return nil, errors.New("undeclared page resource")
		}
		view.files[n] = v
	}
	return view, nil
}

// WebViewAvailable is a static capability and approval check for Settings.
// It must not cause activation or grant any document authority.
func (m *Manager) WebViewAvailable(id string) bool {
	p := m.snapshot().plugins[id]
	return p != nil && p.trusted && m.current(p) && p.webDigest != "" &&
		hasPermission(p.permissions, gp.PermissionWebView) && slices.Contains(m.hostCapabilities, gp.CapabilityWebView)
}
