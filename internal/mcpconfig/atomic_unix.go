//go:build !windows

package mcpconfig

import "os"

func replaceFileAtomic(tmpPath, targetPath string) error {
	return os.Rename(tmpPath, targetPath)
}
