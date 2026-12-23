package ai

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestRetryRename(t *testing.T) {
	other := errors.New("disk full")
	for _, tc := range []struct {
		name, goos string
		failures   int
		err        error
		wantCalls  int
		wantErr    error
	}{
		{"windows recovers from access denied", "windows", 3, os.ErrPermission, 4, nil},
		{"windows recovers from sharing violation", "windows", 1, errSharingViolation, 2, nil},
		{"windows gives up", "windows", 1000, os.ErrPermission, renameRetryLimit, os.ErrPermission},
		{"windows reports other errors at once", "windows", 1000, other, 1, other},
		{"unix never retries", "linux", 1000, os.ErrPermission, 1, os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryRename(tc.goos, func() error {
				calls++
				if calls <= tc.failures {
					return tc.err
				}
				return nil
			}, func(time.Duration) {})
			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) {
				t.Fatalf("calls=%d err=%v; want %d, %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
}
