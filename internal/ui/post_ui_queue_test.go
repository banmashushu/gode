package ui

import (
	"runtime"
	"strings"
)

// postUICallbackQueue returns a testPostUIHook that queues only callbacks whose
// poster matches. Tests that count callbacks, or hold back one of them, need it:
// the workspace file watcher and the AI hub, which windows share, also post
// callbacks, at any time.
func postUICallbackQueue(ch chan<- func(), match func(poster runtime.Frame) bool) func(func()) {
	return func(fn func()) {
		pcs := make([]uintptr, 8)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".(*App).postUI") {
				if poster, _ := frames.Next(); match(poster) {
					ch <- fn
				}
				return
			}
			if !more {
				return
			}
		}
	}
}
