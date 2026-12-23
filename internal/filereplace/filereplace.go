// Package filereplace swaps a finished temp file into place.
//
// Windows refuses to replace a file while another program (a second Gode, an
// indexer or a virus scanner) briefly holds it open, so those refusals are
// retried for a short while. Other systems replace open files and never retry.
package filereplace

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"time"
)

const (
	retryLimit = 10
	retryDelay = 5 * time.Millisecond
	// errSharingViolation is Windows ERROR_SHARING_VIOLATION.
	errSharingViolation = syscall.Errno(32)
)

// Rename atomically replaces path with tmp.
func Rename(tmp, path string) error {
	return Retry(func() error { return os.Rename(tmp, path) })
}

// Retry calls replace until it succeeds or fails for another reason than the
// file being held open. The program holding the file may be writing to it, so
// a replace that must not lose such a change has to check for one each time.
func Retry(replace func() error) error {
	return retry(runtime.GOOS, replace, time.Sleep)
}

func retry(goos string, replace func() error, sleep func(time.Duration)) error {
	err := replace()
	for attempt := 1; attempt < retryLimit && goos == "windows" && isTransient(err); attempt++ {
		sleep(time.Duration(attempt) * retryDelay)
		err = replace()
	}
	return err
}

func isTransient(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, errSharingViolation)
}
