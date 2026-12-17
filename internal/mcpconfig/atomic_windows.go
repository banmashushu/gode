//go:build windows

package mcpconfig

import (
	"golang.org/x/sys/windows"
)

func replaceFileAtomic(tmpPath, targetPath string) error {
	from, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(targetPath)
	if err != nil {
		return err
	}
	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	return windows.MoveFileEx(from, to, flags)
}
