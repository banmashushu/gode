// Package fsident captures file identities that stay valid after the path they
// were read from is renamed or replaced.
//
// On Windows os.Stat and os.Lstat record only the path. The volume and file
// index are read by the first os.SameFile call, so a baseline kept across a
// rename silently resolves to whatever occupies the path by then and matches
// the replacement. Baselines that outlive the call capturing them must
// therefore come from this package.
package fsident

import (
	"os"
	"runtime"
)

// Pin loads the identity of info now and returns info. A nil info stays nil.
func Pin(info os.FileInfo) os.FileInfo {
	if info != nil && runtime.GOOS == "windows" {
		_ = os.SameFile(info, info)
	}
	return info
}

// Stat is os.Stat with a pinned identity.
func Stat(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return Pin(info), nil
}

// Lstat is os.Lstat with a pinned identity.
func Lstat(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	return Pin(info), nil
}
