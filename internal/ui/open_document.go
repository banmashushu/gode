package ui

import (
	"os"
	"path/filepath"
)

// OpenFileInExistingWindow routes a Finder document on the UI thread. Loose
// files can use the focused editor without making their parent a workspace.
func OpenFileInExistingWindow(path string, looseFile bool) bool {
	winRegMu.Lock()
	apps := make([]*App, 0, len(windowOrder))
	var focused *App
	for _, w := range windowOrder {
		app := liveWindowAppLocked(w)
		if app == nil {
			continue
		}
		apps = append(apps, app)
		if w == lastFocusedWin {
			focused = app
		}
	}
	winRegMu.Unlock()

	app, document := documentWindow(path, apps, focused)
	if app == nil && looseFile && len(apps) > 0 {
		app, document = focused, path
		if app == nil {
			app = apps[len(apps)-1]
		}
	}
	if app == nil {
		return false
	}
	app.openFileTab(document)
	app.win.Invalidate()
	markWindowFocused(app.win)
	focusWindowFunc(app.win)
	return true
}

func documentWindow(path string, apps []*App, focused *App) (*App, string) {
	type mount struct {
		app  *App
		dir  string
		info os.FileInfo
	}
	var mounts []mount
	for _, app := range apps {
		if app == nil || app.eng == nil {
			continue
		}
		for _, root := range app.eng.WorkspaceRoots() {
			if info, err := os.Stat(root.Dir); err == nil {
				mounts = append(mounts, mount{app, root.Dir, info})
			}
		}
	}

	// Match the nearest ancestor by filesystem identity. Keep the selected
	// spelling below the mount (a symlink may already have an edited tab).
	match := func(file string) (*App, string) {
		for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
			var owner *mount
			if info, err := os.Stat(dir); err == nil {
				for i := range mounts {
					m := &mounts[i]
					if os.SameFile(info, m.info) && (owner == nil || m.app == focused) {
						owner = m
					}
				}
			}
			if owner != nil {
				rel, _ := filepath.Rel(dir, file)
				return owner.app, filepath.Join(owner.dir, rel)
			}
			if filepath.Dir(dir) == dir {
				return nil, ""
			}
		}
	}
	if app, document := match(path); app != nil {
		return app, document
	}
	// A link outside an open project can still point to a file inside it.
	if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
		return match(real)
	}
	return nil, ""
}
