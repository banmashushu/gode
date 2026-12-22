//go:build windows

package gotools

import (
	"fmt"
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type jobObjectBasicAccountingInfo struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// ProcessGroup manages a Windows Job Object for a launched child command so
// cancellation or drift terminates the entire process tree and waits until
// ActiveProcesses reaches zero.
type ProcessGroup struct {
	mu     sync.Mutex
	job    windows.Handle
	pid    int
	closed bool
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

// AttachProcessGroup creates a Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE and assigns cmd.Process to it.
func AttachProcessGroup(cmd *exec.Cmd) *ProcessGroup {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return &ProcessGroup{}
	}
	pg := &ProcessGroup{pid: cmd.Process.Pid}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return pg
	}
	var limitInfo windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limitInfo.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limitInfo)),
		uint32(unsafe.Sizeof(limitInfo)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return pg
	}
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return pg
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	_ = windows.CloseHandle(procHandle)
	if assignErr != nil {
		_ = windows.CloseHandle(job)
		return pg
	}
	pg.job = job
	return pg
}

// PGID returns the tracked root PID, or 0 if unset.
func (pg *ProcessGroup) PGID() int {
	if pg == nil {
		return 0
	}
	return pg.pid
}

// Kill immediately terminates every process assigned to the Job Object.
func (pg *ProcessGroup) Kill() error {
	if pg == nil {
		return nil
	}
	pg.mu.Lock()
	job := pg.job
	closed := pg.closed
	pid := pg.pid
	pg.mu.Unlock()
	if job != 0 && !closed {
		return windows.TerminateJobObject(job, 1)
	}
	return KillProcessGroup(pid)
}

func (pg *ProcessGroup) activeProcessesLocked() (uint32, error) {
	if pg.job == 0 || pg.closed {
		return 0, nil
	}
	var acct jobObjectBasicAccountingInfo
	err := windows.QueryInformationJobObject(
		pg.job,
		windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&acct)),
		uint32(unsafe.Sizeof(acct)),
		nil,
	)
	if err != nil {
		return 0, err
	}
	return acct.ActiveProcesses, nil
}

// KillAndWait terminates every process in the Job Object and waits until
// ActiveProcesses reaches zero or maxWait elapses.
func (pg *ProcessGroup) KillAndWait(maxWait time.Duration) error {
	if pg == nil {
		return nil
	}
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	pg.mu.Lock()
	job := pg.job
	closed := pg.closed
	pid := pg.pid
	pg.mu.Unlock()
	if job == 0 || closed {
		return KillAndWaitProcessGroup(pid, maxWait)
	}
	_ = windows.TerminateJobObject(job, 1)
	deadline := time.Now().Add(maxWait)
	for {
		pg.mu.Lock()
		active, err := pg.activeProcessesLocked()
		pg.mu.Unlock()
		if err != nil || active == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("windows job object for pid %d still has %d active processes after %s", pid, active, maxWait)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// WaitExitedOrKill verifies after cmd.Wait() that no descendant processes remain
// active in the Job Object; if any remain, it terminates the job and waits.
func (pg *ProcessGroup) WaitExitedOrKill(maxWait time.Duration) error {
	if pg == nil {
		return nil
	}
	pg.mu.Lock()
	active, err := pg.activeProcessesLocked()
	job := pg.job
	closed := pg.closed
	pg.mu.Unlock()
	if job == 0 || closed {
		return nil
	}
	if err == nil && active == 0 {
		return nil
	}
	return pg.KillAndWait(maxWait)
}

// Close closes the underlying Job Object handle.
func (pg *ProcessGroup) Close() error {
	if pg == nil {
		return nil
	}
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if pg.closed || pg.job == 0 {
		return nil
	}
	pg.closed = true
	job := pg.job
	pg.job = 0
	return windows.CloseHandle(job)
}

// KillProcessGroup terminates process pid on Windows when no Job Object is held.
func KillProcessGroup(pgid int) error {
	if pgid <= 0 {
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pgid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
}

// KillAndWaitProcessGroup terminates process pid and waits for it to exit.
func KillAndWaitProcessGroup(pgid int, maxWait time.Duration) error {
	if pgid <= 0 {
		return nil
	}
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pgid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	_ = windows.TerminateProcess(h, 1)
	waitMs := uint32(maxWait.Milliseconds())
	if waitMs == 0 {
		waitMs = 1
	}
	ev, waitErr := windows.WaitForSingleObject(h, waitMs)
	if waitErr != nil {
		return waitErr
	}
	if ev == uint32(windows.WAIT_TIMEOUT) {
		return fmt.Errorf("process %d did not exit within %s", pgid, maxWait)
	}
	return nil
}
