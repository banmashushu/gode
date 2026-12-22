//go:build !unix && !windows

package gotools

import (
	"os"
	"os/exec"
	"time"
)

// ProcessGroup provides a fallback process handle wrapper on platforms without
// Unix process groups or Windows Job Objects.
type ProcessGroup struct {
	proc *os.Process
	pid  int
}

// ConfigureProcessGroup configures cmd before Start() with a bounded WaitDelay.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
}

// AttachProcessGroup captures cmd.Process after Start().
func AttachProcessGroup(cmd *exec.Cmd) *ProcessGroup {
	if cmd == nil || cmd.Process == nil {
		return &ProcessGroup{}
	}
	return &ProcessGroup{proc: cmd.Process, pid: cmd.Process.Pid}
}

// PGID returns the tracked PID, or 0 if unset.
func (pg *ProcessGroup) PGID() int {
	if pg == nil {
		return 0
	}
	return pg.pid
}

// Kill terminates the tracked process.
func (pg *ProcessGroup) Kill() error {
	if pg == nil || pg.proc == nil {
		return nil
	}
	_ = pg.proc.Kill()
	return nil
}

// KillAndWait terminates the tracked process.
func (pg *ProcessGroup) KillAndWait(_ time.Duration) error {
	return pg.Kill()
}

// WaitExitedOrKill is a no-op fallback after cmd.Wait().
func (pg *ProcessGroup) WaitExitedOrKill(_ time.Duration) error { return nil }

// Close releases resources held by ProcessGroup.
func (pg *ProcessGroup) Close() error { return nil }

// KillProcessGroup is a fallback stub on unsupported platforms.
func KillProcessGroup(_ int) error { return nil }

// KillAndWaitProcessGroup is a fallback stub on unsupported platforms.
func KillAndWaitProcessGroup(_ int, _ time.Duration) error { return nil }
