package ai

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"time"
)

const (
	renameRetryLimit = 10
	renameRetryDelay = 5 * time.Millisecond
	// errSharingViolation is Windows ERROR_SHARING_VIOLATION.
	errSharingViolation = syscall.Errno(32)
)

// renameReplacing atomically replaces path with tmp. Windows refuses the
// rename while another process (a second Gode, an indexer or a virus scanner)
// briefly holds path open, so those refusals are retried for a short while.
func renameReplacing(tmp, path string) error {
	return retryRename(runtime.GOOS, func() error { return os.Rename(tmp, path) }, time.Sleep)
}

func retryRename(goos string, rename func() error, sleep func(time.Duration)) error {
	err := rename()
	for attempt := 1; attempt < renameRetryLimit && goos == "windows" && isTransientRenameError(err); attempt++ {
		sleep(time.Duration(attempt) * renameRetryDelay)
		err = rename()
	}
	return err
}

func isTransientRenameError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, errSharingViolation)
}
