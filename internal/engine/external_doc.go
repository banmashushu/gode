package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/deps"
)

// ErrReadOnlyExternal is returned when an edit, save, or format operation targets
// a read-only external library file (such as GOROOT, GOMODCACHE, .m2, or a zip:// entry).
var ErrReadOnlyExternal = errors.New("external library document is read-only")

const (
	maxExternalDirEntries       = 2000
	classSkeletonInspectTimeout = 5 * time.Second
)

// inspectClassSkeletonFn is the package-level seam used by openZipDocument to inspect
// Java .class files inside .jar/.zip archives via javap; tests may override it.
var inspectClassSkeletonFn = deps.InspectClassSkeleton

// IsExternalPath reports whether path refers to a virtual archive URI (zip://),
// a filesystem path outside all mounted workspace roots, or a third-party dependency
// tree inside a workspace (such as node_modules, site-packages, dist-packages, or .venv/venv).
func (e *Engine) IsExternalPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	if deps.IsZipURI(p) {
		return true
	}

	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		resolved, _, err := e.ResolvePath(p)
		if err != nil {
			return false
		}
		abs = resolved
	}

	if r, rel, ok := e.RootForAbsPath(abs); ok {
		return isWorkspaceExternalDepRelPath(r.Dir, rel)
	}

	// Resolve symlinks to avoid false positives when a workspace root sits behind
	// an OS symlink (for example macOS /var -> /private/var).
	if realAbs, err := filepath.EvalSymlinks(abs); err == nil {
		realAbs = filepath.Clean(realAbs)
		for _, r := range e.WorkspaceRoots() {
			if realRoot, rErr := filepath.EvalSymlinks(r.Dir); rErr == nil {
				if rel, ok := pathWithinDir(realRoot, realAbs); ok {
					return isWorkspaceExternalDepRelPath(realRoot, rel)
				}
			}
		}
	}
	return true
}

// isWorkspaceExternalDepRelPath reports whether rel (slash-separated path relative to rootDir)
// resides inside a third-party dependency directory within the workspace that must be read-only.
func isWorkspaceExternalDepRelPath(rootDir, rel string) bool {
	if rel == "" {
		return false
	}
	segs := strings.Split(filepath.ToSlash(rel), "/")
	for i, seg := range segs {
		lower := strings.ToLower(seg)
		switch lower {
		case "node_modules", "site-packages", "dist-packages", ".venv":
			return true
		case "venv":
			if i+1 < len(segs) {
				switch strings.ToLower(segs[i+1]) {
				case "lib", "lib64", "include", "bin", "scripts", "site-packages", "dist-packages", "share", "pyvenv.cfg":
					return true
				}
			}
			if rootDir != "" {
				venvDir := filepath.Join(append([]string{rootDir}, segs[:i+1]...)...)
				if info, err := os.Stat(filepath.Join(venvDir, "pyvenv.cfg")); err == nil && !info.IsDir() {
					return true
				}
			}
		}
	}
	return false
}

func cleanDocKey(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if deps.IsZipURI(p) {
		if archive, inner, ok := deps.ParseZipURI(p); ok && inner != "" {
			return deps.FormatZipURI(archive, inner)
		}
		return p
	}
	return filepath.Clean(p)
}

func zipDisplayRelPath(archivePath, innerPath string) string {
	return filepath.Base(archivePath) + "!/" + innerPath
}

// openZipDocument loads a read-only file directly from a .zip/.jar archive into memory
// without extracting to disk or sending invalid virtual URIs to any LSP server.
func (e *Engine) openZipDocument(zipURI string) (*Document, error) {
	archivePath, innerPath, ok := deps.ParseZipURI(zipURI)
	if !ok || innerPath == "" {
		return nil, fmt.Errorf("%w: %q", deps.ErrInvalidZipURI, zipURI)
	}
	canonURI := deps.FormatZipURI(archivePath, innerPath)

	e.mu.RLock()
	if doc, exists := e.docs[canonURI]; exists {
		e.mu.RUnlock()
		return doc, nil
	}
	e.mu.RUnlock()

	data, err := deps.ReadZipFile(canonURI)
	if err != nil {
		return nil, err
	}

	sizeBytes := int64(len(data))
	largeFile := IsLargeFile(sizeBytes)
	binaryFile := IsBinaryBytes(data)
	text := ""
	langFileName := path.Base(innerPath)
	languageID := detectBuiltinLanguageID(innerPath)

	if className, isClass := javaClassNameFromZipInnerPath(innerPath); isClass {
		if skel, skelErr := e.inspectJavaClassSkeleton(archivePath, className); skelErr == nil && strings.TrimSpace(skel) != "" {
			text = skel
			sizeBytes = int64(len(text))
			largeFile = IsLargeFile(sizeBytes)
			binaryFile = false
			langFileName = strings.TrimSuffix(path.Base(innerPath), path.Ext(innerPath)) + ".java"
			languageID = "java"
		}
	}

	if !binaryFile && text == "" {
		text = string(data)
	}

	orig := editor.NewBuffer(text)
	buf := editor.NewBuffer(text)
	if !binaryFile && !largeFile {
		if lang := EditorLanguageForText(langFileName, text); lang != nil {
			orig.SetLanguage(lang)
			buf.SetLanguage(lang)
		}
	}

	doc := &Document{
		AbsPath:          canonURI,
		RelPath:          zipDisplayRelPath(archivePath, innerPath),
		URI:              canonURI,
		VirtualURI:       canonURI,
		LanguageID:       languageID,
		LargeFile:        largeFile,
		BinaryFile:       binaryFile,
		ExternalReadOnly: true,
		SizeBytes:        sizeBytes,
		Original:         orig,
		Buffer:           buf,
	}

	e.mu.Lock()
	if existing, exists := e.docs[canonURI]; exists {
		e.mu.Unlock()
		return existing, nil
	}
	e.docs[canonURI] = doc
	if e.activeFile == "" {
		e.activeFile = canonURI
		e.cursorLine = 1
		e.cursorCol = 1
	}
	e.mu.Unlock()

	return doc, nil
}

func javaClassNameFromZipInnerPath(innerPath string) (string, bool) {
	clean := strings.TrimPrefix(strings.TrimSpace(innerPath), "/")
	if !strings.HasSuffix(strings.ToLower(clean), ".class") {
		return "", false
	}
	if strings.HasPrefix(clean, "META-INF/versions/") {
		rest := strings.TrimPrefix(clean, "META-INF/versions/")
		if idx := strings.IndexByte(rest, '/'); idx > 0 && idx+1 < len(rest) {
			clean = rest[idx+1:]
		}
	}
	noExt := clean[:len(clean)-len(".class")]
	if noExt == "" {
		return "", false
	}
	return strings.ReplaceAll(noExt, "/", "."), true
}

func (e *Engine) inspectJavaClassSkeleton(archivePath, className string) (string, error) {
	fn := inspectClassSkeletonFn
	if fn == nil {
		return "", errors.New("class skeleton inspector unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), classSkeletonInspectTimeout)
	defer cancel()
	return fn(ctx, e.resolveJavapBin(), archivePath, className)
}

func (e *Engine) resolveJavapBin() string {
	if e.depsMgr != nil {
		if p, ok := e.depsMgr.Provider("maven"); ok {
			if mp, ok := p.(*deps.MavenProvider); ok && strings.TrimSpace(mp.JavapBin) != "" {
				return strings.TrimSpace(mp.JavapBin)
			}
		}
	}
	javapName := "javap"
	if runtime.GOOS == "windows" {
		javapName = "javap.exe"
	}
	checkJavaHome := func(javaHome string) string {
		javaHome = strings.TrimSpace(javaHome)
		if javaHome == "" {
			return ""
		}
		cand := filepath.Join(filepath.Clean(javaHome), "bin", javapName)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
		return ""
	}
	for _, pid := range []string{"maven", "gradle"} {
		if env := e.depsEnvFor(pid); len(env) > 0 {
			if bin := checkJavaHome(env["JAVA_HOME"]); bin != "" {
				return bin
			}
		}
	}
	if bin := checkJavaHome(os.Getenv("JAVA_HOME")); bin != "" {
		return bin
	}
	return "javap"
}

// ListExternalDir lists immediate children of an external library root ("dir" or "zip")
// at subPath, rejecting any path traversal outside rootPath.
func (e *Engine) ListExternalDir(kind, rootPath, subPath string) ([]ExternalDirEntry, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return nil, errors.New("external library root path is empty")
	}

	switch kind {
	case "zip":
		entries, err := deps.ListZipDir(rootPath, subPath)
		if err != nil {
			return nil, err
		}
		limit := len(entries)
		if limit > maxExternalDirEntries {
			limit = maxExternalDirEntries
		}
		out := make([]ExternalDirEntry, 0, limit)
		for _, ent := range entries[:limit] {
			out = append(out, ExternalDirEntry{
				Name:    ent.Name,
				Path:    deps.FormatZipURI(rootPath, ent.InnerPath),
				SubPath: ent.InnerPath,
				IsDir:   ent.IsDir,
				Size:    ent.Size,
			})
		}
		return out, nil

	case "dir":
		cleanRoot := filepath.Clean(rootPath)
		if absRoot, err := filepath.Abs(cleanRoot); err == nil {
			cleanRoot = filepath.Clean(absRoot)
		}
		targetDir, err := resolveSafeExternalSubDir(cleanRoot, subPath)
		if err != nil {
			return nil, err
		}

		dirEntries, err := os.ReadDir(targetDir)
		if err != nil {
			return nil, err
		}

		out := make([]ExternalDirEntry, 0, min(len(dirEntries), maxExternalDirEntries))
		for _, ent := range dirEntries {
			name := ent.Name()
			if name == ".git" || name == ".DS_Store" {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(targetDir, name))
			rel, rErr := filepath.Rel(cleanRoot, fullPath)
			if rErr != nil {
				continue
			}
			isDir := ent.IsDir()
			var size int64
			if !isDir {
				if info, iErr := ent.Info(); iErr == nil {
					size = info.Size()
				}
			}
			out = append(out, ExternalDirEntry{
				Name:    name,
				Path:    fullPath,
				SubPath: filepath.ToSlash(rel),
				IsDir:   isDir,
				Size:    size,
			})
		}

		sort.Slice(out, func(i, j int) bool {
			if out[i].IsDir != out[j].IsDir {
				return out[i].IsDir
			}
			li := strings.ToLower(out[i].Name)
			lj := strings.ToLower(out[j].Name)
			if li != lj {
				return li < lj
			}
			return out[i].Name < out[j].Name
		})
		if len(out) > maxExternalDirEntries {
			out = out[:maxExternalDirEntries]
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unsupported external library kind %q", kind)
	}
}

func resolveSafeExternalSubDir(cleanRoot, subPath string) (string, error) {
	sub := strings.TrimSpace(subPath)
	if sub == "" || sub == "." {
		return cleanRoot, nil
	}
	if filepath.IsAbs(sub) || strings.HasPrefix(sub, "/") || strings.HasPrefix(sub, `\`) {
		return "", fmt.Errorf("external sub_path %q must be relative", subPath)
	}
	if hasPathTraversalSegment(sub) {
		return "", fmt.Errorf("external sub_path %q escapes root directory", subPath)
	}
	norm := strings.ReplaceAll(sub, `\`, "/")
	targetDir := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(norm)))
	if _, ok := pathWithinDir(cleanRoot, targetDir); !ok {
		return "", fmt.Errorf("external sub_path %q escapes root directory", subPath)
	}

	// Verify symlinks cannot redirect the target directory outside cleanRoot.
	if realRoot, err1 := filepath.EvalSymlinks(cleanRoot); err1 == nil {
		if realTarget, err2 := filepath.EvalSymlinks(targetDir); err2 == nil {
			if _, ok := pathWithinDir(filepath.Clean(realRoot), filepath.Clean(realTarget)); !ok {
				return "", fmt.Errorf("external sub_path %q resolves outside root directory", subPath)
			}
		}
	}
	return targetDir, nil
}

func hasPathTraversalSegment(p string) bool {
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}
