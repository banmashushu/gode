//go:build !windows

package ipc

import "syscall"

const socketConnectionRefused = syscall.ECONNREFUSED
