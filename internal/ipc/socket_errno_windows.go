package ipc

import "golang.org/x/sys/windows"

// AF_UNIX connect reports a Winsock error, distinct from Go's synthetic
// syscall.ECONNREFUSED on Windows.
const socketConnectionRefused = windows.WSAECONNREFUSED
