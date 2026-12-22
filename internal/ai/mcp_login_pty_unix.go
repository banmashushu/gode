//go:build darwin || linux

package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// runMCPCommandWithPTY runs an MCP login/logout CLI inside a background PTY so
// CLIs that require an interactive terminal (such as `claude mcp login <http-server>`)
// proceed into browser OAuth instead of failing immediately with "this isn't an
// interactive terminal". Falls back cleanly (usedPTY=false) if PTY allocation fails.
func runMCPCommandWithPTY(ctx context.Context, argv []string, workDir string, env []string) (int, string, error, bool) {
	ptmx, tty, err := openBackgroundPTY()
	if err != nil {
		return 0, "", nil, false
	}
	_ = unix.IoctlSetWinsize(int(ptmx.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80})

	cmd := exec.Command(argv[0], argv[1:]...)
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = workDir
	}
	if len(env) > 0 {
		cmd.Env = slices.Clone(env)
	} else {
		cmd.Env = os.Environ()
	}
	cmd.Stdin = tty
	cmd.Stdout = tty
	cmd.Stderr = tty
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		_ = tty.Close()
		_ = ptmx.Close()
		return -1, "", fmt.Errorf("启动 MCP 命令失败: %w", err), true
	}
	_ = tty.Close()

	var closePTMXOnce sync.Once
	closePTMX := func() {
		closePTMXOnce.Do(func() {
			_ = ptmx.Close()
		})
	}

	outBuf := &acpBoundedBuffer{max: maxMCPCommandOutputLen}
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 4096)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				_, _ = outBuf.Write(buf[:n])
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, syscall.EIO) {
					return
				}
				return
			}
		}
	}()

	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killChildProcGroup(cmd)
			closePTMX()
		case <-doneWatch:
		}
	}()

	waitErr := cmd.Wait()
	close(doneWatch)

	// Allow any buffered PTY output to flush before closing master (also protects
	// against grandchildren that inherited the slave FD keeping ptmx open).
	drainTimer := time.NewTimer(200 * time.Millisecond)
	select {
	case <-readerDone:
		drainTimer.Stop()
	case <-drainTimer.C:
	}
	closePTMX()
	<-readerDone

	sanitized := sanitizeMCPOutput(outBuf.String())
	if ctx.Err() != nil {
		return -1, sanitized, ctx.Err(), true
	}
	if waitErr == nil {
		return 0, sanitized, nil, true
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode(), sanitized, waitErr, true
	}
	return -1, sanitized, waitErr, true
}
