package cli

import (
	"log"
	"os"
	"path/filepath"

	"gode/internal/config"
	godeui "gode/internal/ui"
)

// openFinderItem receives the decoded path from AppKit. Paths delivered here
// are literal file or folder names, including names containing colons.
func openFinderItem(path string, openFolder func(string), openWindow func(string, string)) {
	info, err := os.Stat(path)
	if err != nil {
		log.Printf("open Finder item %q: %v", path, err)
		return
	}
	if info.IsDir() {
		openFolder(path)
		return
	}
	if !info.Mode().IsRegular() {
		return
	}

	document := path
	root := nearestProjectRoot(filepath.Dir(path))
	// Prefer a link's own project and spelling. If it has no project, look
	// for the target's owning project before treating the link as a loose file.
	if root == "" {
		if target, err := filepath.EvalSymlinks(path); err == nil && target != path {
			if targetRoot := nearestProjectRoot(filepath.Dir(target)); targetRoot != "" {
				root, document = targetRoot, target
			}
		}
	}
	if godeui.OpenFileInExistingWindow(path, root == "") {
		return
	}
	if root == "" {
		root = resolveDefaultGUIWorkspace("/", config.Load(config.DefaultPath()))
	}
	openWindow(root, document)
}
