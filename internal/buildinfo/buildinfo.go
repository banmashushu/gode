// Package buildinfo reports Gode's semantic version, VCS build metadata,
// GitHub Releases update checking, and SHA256-verified self-updating.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
)

// DefaultVersion matches mygo.json and is updated by scripts/release.sh.
const DefaultVersion = "0.6.14"

// Info describes the running Gode build.
type Info struct {
	Version     string
	Commit      string
	ShortCommit string
	BuildTime   string
	Dirty       bool
	GoVersion   string
	OS          string
	Arch        string
}

var (
	mu         sync.RWMutex
	appVersion = DefaultVersion
	changelog  string
)

// SetChangelog stores embedded release notes (CHANGELOG.md) for the About UI.
func SetChangelog(md string) {
	mu.Lock()
	changelog = strings.TrimSpace(md)
	mu.Unlock()
}

// Changelog returns the embedded release notes markdown, if available.
func Changelog() string {
	mu.RLock()
	defer mu.RUnlock()
	return changelog
}

// SetAppVersion overrides the semantic version (e.g. from embedded mygo.json).
func SetAppVersion(v string) {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if v == "" {
		return
	}
	mu.Lock()
	appVersion = v
	mu.Unlock()
}

// Current returns the running binary's version and embedded VCS metadata.
func Current() Info {
	mu.RLock()
	ver := appVersion
	mu.RUnlock()
	info := Info{
		Version:   ver,
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				info.Commit = s.Value
				if len(s.Value) >= 7 {
					info.ShortCommit = s.Value[:7]
				} else {
					info.ShortCommit = s.Value
				}
			case "vcs.time":
				info.BuildTime = s.Value
			case "vcs.modified":
				info.Dirty = s.Value == "true"
			}
		}
	}
	return info
}

// Label returns a concise version badge such as "v0.3.0 · 986137e".
func (i Info) Label() string {
	v := "v" + strings.TrimPrefix(i.Version, "v")
	if i.ShortCommit == "" {
		return v
	}
	suffix := i.ShortCommit
	if i.Dirty {
		suffix += "*"
	}
	return v + " · " + suffix
}

// ShortBuildTime formats BuildTime as "YYYY-MM-DD HH:MM UTC" when available.
func (i Info) ShortBuildTime() string {
	if i.BuildTime == "" {
		return "—"
	}
	t := strings.Replace(i.BuildTime, "T", " ", 1)
	if len(t) >= 16 {
		return t[:16] + " UTC"
	}
	return t
}

// Diagnostics returns a copy-ready diagnostics block for bug reports.
func (i Info) Diagnostics(goPath, goplsPath, dlvPath, gitPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Gode %s\n", i.Label())
	if i.Commit != "" {
		fmt.Fprintf(&b, "Commit: %s (dirty=%v)\n", i.Commit, i.Dirty)
	}
	if i.BuildTime != "" {
		fmt.Fprintf(&b, "Built: %s\n", i.BuildTime)
	}
	fmt.Fprintf(&b, "Runtime: %s (%s/%s)\n", i.GoVersion, i.OS, i.Arch)
	fmt.Fprintf(&b, "Go: %s\ngopls: %s\ndlv: %s\nGit: %s\n",
		nonEmptyOrDash(goPath), nonEmptyOrDash(goplsPath), nonEmptyOrDash(dlvPath), nonEmptyOrDash(gitPath))
	return strings.TrimRight(b.String(), "\n")
}

func nonEmptyOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(PATH)"
	}
	return s
}
