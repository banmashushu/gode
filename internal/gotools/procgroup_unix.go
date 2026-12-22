//go:build unix

package gotools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ProcessGroup tracks the OS process group for a launched child command so
// cancellation or drift terminates the entire descendant tree (e.g. `go`
// driver plus compiled `*.test` binaries) and waits until every descendant
// has exited.
type ProcessGroup struct {
	mu     sync.Mutex
	pgid   int
	killed bool
}

// ConfigureProcessGroup configures cmd before Start() so it starts in its own
// process group (Setpgid: true) and its Cancel hook terminates the entire
// process group with SIGKILL.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
}

// AttachProcessGroup captures the running process group ID immediately after
// cmd.Start() succeeds.
func AttachProcessGroup(cmd *exec.Cmd) *ProcessGroup {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return &ProcessGroup{}
	}
	return &ProcessGroup{pgid: cmd.Process.Pid}
}

// PGID returns the tracked process group ID, or 0 if unset.
func (pg *ProcessGroup) PGID() int {
	if pg == nil {
		return 0
	}
	return pg.pgid
}

// Kill immediately sends SIGKILL to the entire process group (-pgid).
func (pg *ProcessGroup) Kill() error {
	if pg == nil || pg.pgid <= 0 {
		return nil
	}
	pg.mu.Lock()
	pg.killed = true
	pgid := pg.pgid
	pg.mu.Unlock()
	return KillProcessGroup(pgid)
}

// KillAndWait terminates every remaining process in the process group and waits
// until the kernel confirms no processes remain in -pgid (ESRCH) or maxWait
// elapses. Call after cmd.Wait() has reaped the direct child.
func (pg *ProcessGroup) KillAndWait(maxWait time.Duration) error {
	if pg == nil || pg.pgid <= 0 {
		return nil
	}
	return KillAndWaitProcessGroup(pg.pgid, maxWait)
}

// WaitExitedOrKill verifies after cmd.Wait() that no descendant processes remain
// alive in -pgid; if any orphan descendants remain, it kills the process group
// and waits until every descendant has exited.
func (pg *ProcessGroup) WaitExitedOrKill(maxWait time.Duration) error {
	if pg == nil || pg.pgid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pg.pgid, 0); errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return KillAndWaitProcessGroup(pg.pgid, maxWait)
}

// Close releases any platform resources held by ProcessGroup.
func (pg *ProcessGroup) Close() error { return nil }

// KillProcessGroup sends SIGKILL to every process in process group pgid.
func KillProcessGroup(pgid int) error {
	if pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// KillAndWaitProcessGroup ensures every process in process group pgid is killed
// and reaped (syscall.Kill(-pgid, 0) returns ESRCH) within maxWait. Must be
// called after the direct group leader has been waited on via cmd.Wait().
func KillAndWaitProcessGroup(pgid int, maxWait time.Duration) error {
	if pgid <= 0 {
		return nil
	}
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	// Probe first so an already-empty process group returns immediately
	// without signaling a potentially recycled PID.
	if probeErr := syscall.Kill(-pgid, 0); errors.Is(probeErr, syscall.ESRCH) {
		return nil
	}
	deadline := time.Now().Add(maxWait)
	for {
		err := syscall.Kill(-pgid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil && !errors.Is(err, syscall.EPERM) {
			return err
		}
		if probeErr := syscall.Kill(-pgid, 0); errors.Is(probeErr, syscall.ESRCH) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("process group %d still has active descendants after %s", pgid, maxWait)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
